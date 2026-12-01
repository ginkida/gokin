package security

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ===========================================================================
// Sandbox — DefaultSandboxConfig (0% → full)
// ===========================================================================

func TestSandbox_DefaultConfig(t *testing.T) {
	cfg := DefaultSandboxConfig()
	if !cfg.Enabled {
		t.Error("default sandbox should be enabled")
	}
	if cfg.EnableSeccomp {
		t.Error("seccomp should be off by default")
	}
	if cfg.ReadOnly {
		t.Error("readonly should be off by default")
	}
}

// ===========================================================================
// Sandbox — IsSandboxSupported / IsLinux (0% → full)
// ===========================================================================

func TestSandbox_IsSandboxSupported(t *testing.T) {
	chroot, seccomp := IsSandboxSupported()
	if runtime.GOOS == "linux" {
		if !chroot || !seccomp {
			t.Errorf("on Linux: chroot=%v seccomp=%v, want both true", chroot, seccomp)
		}
	} else {
		if chroot || seccomp {
			t.Errorf("on non-Linux: chroot=%v seccomp=%v, want both false", chroot, seccomp)
		}
	}
}

func TestSandbox_IsLinux(t *testing.T) {
	got := IsLinux()
	want := runtime.GOOS == "linux"
	if got != want {
		t.Errorf("IsLinux() = %v, want %v", got, want)
	}
}

// ===========================================================================
// sandboxPATH (0% → full)
// ===========================================================================

func TestSandbox_PATH(t *testing.T) {
	p := sandboxPATH()
	if p == "" {
		t.Fatal("sandboxPATH should not be empty")
	}
	if !strings.Contains(p, "/usr/bin") {
		t.Errorf("sandboxPATH should contain /usr/bin, got %q", p)
	}
	if runtime.GOOS == "darwin" {
		if !strings.Contains(p, "/opt/homebrew/bin") {
			t.Errorf("on macOS sandboxPATH should contain /opt/homebrew/bin, got %q", p)
		}
	}
}

// ===========================================================================
// safeEnvironment (0% → full)
// ===========================================================================

func TestSandbox_SafeEnvironment(t *testing.T) {
	dir := t.TempDir()
	env := safeEnvironment(dir)
	if len(env) == 0 {
		t.Fatal("safeEnvironment should return non-empty env")
	}

	foundPath, foundHome := false, false
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			foundPath = true
		}
		if strings.HasPrefix(e, "HOME=") {
			foundHome = true
			if !strings.HasSuffix(e, dir) {
				t.Errorf("HOME should be workDir, got %q", e)
			}
		}
	}
	if !foundPath {
		t.Error("safeEnvironment should include PATH")
	}
	if !foundHome {
		t.Error("safeEnvironment should include HOME")
	}
}

func TestSandbox_SafeEnvironment_OmitsEmpty(t *testing.T) {
	dir := t.TempDir()
	env := safeEnvironment(dir)
	for _, e := range env {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 && parts[1] == "" {
			t.Errorf("safeEnvironment should omit empty values, found %q", e)
		}
	}
}

// ===========================================================================
// NewSandboxedCommand (0% → full)
// ===========================================================================

func TestSandbox_NewCommand_EmptyWorkDir(t *testing.T) {
	_, err := NewSandboxedCommand(context.Background(), "", "echo hi", DefaultSandboxConfig())
	if err == nil {
		t.Error("NewSandboxedCommand with empty workDir should error")
	}
}

func TestSandbox_NewCommand_NonexistentDir(t *testing.T) {
	_, err := NewSandboxedCommand(context.Background(), "/nonexistent/path/xyz", "echo hi", DefaultSandboxConfig())
	if err == nil {
		t.Error("NewSandboxedCommand with nonexistent dir should error")
	}
}

func TestSandbox_NewCommand_Success(t *testing.T) {
	dir := t.TempDir()
	sc, err := NewSandboxedCommand(context.Background(), dir, "echo hello", DefaultSandboxConfig())
	if err != nil {
		t.Fatalf("NewSandboxedCommand: %v", err)
	}
	if sc == nil || sc.cmd == nil {
		t.Fatal("returned nil command or nil cmd")
	}
}

func TestSandbox_NewCommand_Disabled(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultSandboxConfig()
	cfg.Enabled = false
	sc, err := NewSandboxedCommand(context.Background(), dir, "echo hi", cfg)
	if err != nil {
		t.Fatalf("NewSandboxedCommand: %v", err)
	}
	if sc == nil {
		t.Fatal("returned nil")
	}
}

// ===========================================================================
// SandboxedCommand.Run (0% → full)
// ===========================================================================

// Enforcement assertions may skip only after the real bash policy probe gives
// an explicit host capability failure. Optional unsandboxed fallback is never
// evidence that isolation works.
func requireSandboxExec(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("sandbox uses bash")
	}
	var capability *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		capability = exec.CommandContext(t.Context(), "bwrap", "--unshare-all", "--ro-bind", "/", "/", "--proc", "/proc", "--", "/bin/true")
	case "darwin":
		capability = exec.CommandContext(t.Context(), "sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	default:
		t.Skipf("no bash isolation backend for %s", runtime.GOOS)
	}
	if output, err := capability.CombinedOutput(); err != nil {
		if os.Getenv("GOKIN_TEST_REQUIRE_SANDBOX") == "1" {
			t.Fatalf("sandbox capability required: %v: %s", err, output)
		}
		t.Skipf("OS sandbox capability probe: %v: %s", err, output)
	}
	status := NewSandboxPolicy(t.TempDir(), DefaultSandboxConfig()).Status(context.Background())
	if status.Status != "enforced" {
		t.Fatalf("OS backend works but bash policy is unavailable: %+v", status)
	}
}

func TestSandbox_Run_Success(t *testing.T) {
	requireSandboxExec(t)
	dir := t.TempDir()
	sc, err := NewSandboxedCommand(context.Background(), dir, "echo hello", DefaultSandboxConfig())
	if err != nil {
		t.Fatalf("NewSandboxedCommand: %v", err)
	}

	result := sc.Run(10 * time.Second)
	if result.Error != nil {
		t.Errorf("Run error: %v", result.Error)
	}
	if !strings.Contains(string(result.Stdout), "hello") {
		t.Errorf("stdout = %q, want to contain 'hello'", string(result.Stdout))
	}
}

func TestSandbox_Run_NonZeroExit(t *testing.T) {
	requireSandboxExec(t)
	dir := t.TempDir()
	sc, _ := NewSandboxedCommand(context.Background(), dir, "exit 42", DefaultSandboxConfig())
	result := sc.Run(10 * time.Second)
	if result.ExitCode != 42 {
		t.Errorf("exit code = %d, want 42", result.ExitCode)
	}
}

func TestSandbox_Run_Timeout(t *testing.T) {
	requireSandboxExec(t)
	dir := t.TempDir()
	sc, _ := NewSandboxedCommand(context.Background(), dir, "sleep 10", DefaultSandboxConfig())
	result := sc.Run(100 * time.Millisecond)
	if result.ExitCode == 0 {
		t.Error("timeout should result in non-zero exit code")
	}
}

func TestSandbox_Run_BadCommand(t *testing.T) {
	requireSandboxExec(t)
	dir := t.TempDir()
	sc, _ := NewSandboxedCommand(context.Background(), dir, "this_command_does_not_exist_xyz", DefaultSandboxConfig())
	result := sc.Run(10 * time.Second)
	if result.ExitCode == 0 {
		t.Error("bad command should have non-zero exit code")
	}
}

// ===========================================================================
// readWithTimeout (0% → full)
// ===========================================================================

func TestSandbox_ReadWithTimeout_NonReader(t *testing.T) {
	_, err := readWithTimeout("not a reader", 1*time.Second)
	if err == nil {
		t.Error("readWithTimeout with non-reader should error")
	}
}

func TestSandbox_ReadWithTimeout_Success(t *testing.T) {
	r := strings.NewReader("test data")
	data, err := readWithTimeout(r, 5*time.Second)
	if err != nil {
		t.Errorf("readWithTimeout error: %v", err)
	}
	if string(data) != "test data" {
		t.Errorf("data = %q, want 'test data'", string(data))
	}
}

func TestSandbox_ReadWithTimeout_Timeout(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	_, err = readWithTimeout(r, 50*time.Millisecond)
	if err == nil {
		t.Error("readWithTimeout should timeout on blocking reader")
	}
}

// ===========================================================================
// applySandbox (sandbox_stub.go on non-Linux, 0% → full)
// ===========================================================================

func TestSandbox_ApplySandbox_NonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("non-Linux only test")
	}
	dir := t.TempDir()
	sc, err := NewSandboxedCommand(context.Background(), dir, "echo hi", DefaultSandboxConfig())
	if err != nil {
		t.Fatalf("NewSandboxedCommand: %v", err)
	}
	if sc.cmd.SysProcAttr == nil {
		t.Error("applySandbox should set SysProcAttr on non-Linux")
	}
}

// ===========================================================================
// TLS — WithSSRFRedirectProtection (0% → full)
// ===========================================================================

// httptest servers listen on loopback, which the real guard refuses at dial
// time. Redirect tests therefore allow loopback dials so that the redirect
// check, not the dialer, is what refuses.
func loopbackAllowed(ip net.IP) bool { return !ip.IsLoopback() && DefaultIPValidator.isBlockedIP(ip) }

func TestSandbox_WithSSRFRedirectProtection_BlocksInternalRedirect(t *testing.T) {
	var reached atomic.Bool
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer internal.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/", http.StatusFound)
	}))
	defer bad.Close()

	_, err := withSSRFProtection(&http.Client{}, loopbackAllowed).Get(bad.URL)
	if err == nil || !strings.Contains(err.Error(), "SSRF protection blocked redirect") {
		t.Fatalf("redirect to loopback not refused by the redirect check: %v", err)
	}
	if reached.Load() {
		t.Fatal("redirect target was contacted")
	}
}

func TestSandbox_WithSSRFRedirectProtection_TooManyRedirects(t *testing.T) {
	client := withSSRFProtection(&http.Client{}, loopbackAllowed)
	// Exercise the counter directly: a live redirect chain would leave loopback.
	via := make([]*http.Request, 10)
	req, _ := http.NewRequest(http.MethodGet, "http://8.8.8.8/", nil)
	if err := client.CheckRedirect(req, via); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Fatalf("redirect limit not enforced: %v", err)
	}
	if err := client.CheckRedirect(req, via[:1]); err != nil {
		t.Fatalf("redirect to a public address refused: %v", err)
	}
}

// The DNS-rebinding case: the URL check passed on one answer and the
// connection resolves to an internal address. Only the dial-time guard can
// stop it, so the request here deliberately skips ValidateURLForSSRF.
func TestSandbox_WithSSRFRedirectProtection_RefusesInternalDial(t *testing.T) {
	var reached atomic.Bool
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer internal.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(internal.URL, "http://"))

	for _, client := range []*http.Client{
		WithSSRFRedirectProtection(&http.Client{}),
		WithSSRFRedirectProtection(&http.Client{Transport: &http.Transport{}}),
	} {
		_, err := client.Get("http://localhost:" + port + "/")
		if err == nil || !strings.Contains(err.Error(), "SSRF protection: connection to") {
			t.Fatalf("dial to loopback through a name not refused: %v", err)
		}
	}
	if reached.Load() {
		t.Fatal("internal server was contacted")
	}
}

// A local HTTP proxy (127.0.0.1:7890 and the like) must keep working: the
// guard exempts the configured proxy address and nothing else.
func TestSandbox_WithSSRFRedirectProtection_AllowsConfiguredLoopbackProxy(t *testing.T) {
	var proxied atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Store(r.URL.String())
		_, _ = w.Write([]byte("via proxy"))
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)

	client := WithSSRFRedirectProtection(&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}})
	resp, err := client.Get("http://example.com/page")
	if err != nil {
		t.Fatalf("request through a loopback proxy refused: %v", err)
	}
	_ = resp.Body.Close()
	if got, _ := proxied.Load().(string); got != "http://example.com/page" {
		t.Fatalf("proxy saw %q", got)
	}

	// Without the proxy the same loopback address is refused.
	if _, err := WithSSRFRedirectProtection(&http.Client{}).Get(proxy.URL); err == nil {
		t.Fatal("loopback target reachable when it is not the configured proxy")
	}
}

// ===========================================================================
// TLS — IsProductionMode additional env vars (80% → higher)
// ===========================================================================

func TestSandbox_IsProductionMode_AllEnvs(t *testing.T) {
	cases := []struct {
		env string
		val string
	}{
		{"GO_ENV", "production"},
		{"GO_ENV", "prod"},
		{"APP_ENV", "production"},
		{"APP_ENV", "prod"},
		{"NODE_ENV", "production"},
		{"ENVIRONMENT", "production"},
		{"ENVIRONMENT", "prod"},
		{"PRODUCTION", "1"},
		{"PRODUCTION", "true"},
		{"PRODUCTION", "TRUE"},
	}

	for _, tc := range cases {
		t.Run(tc.env+"="+tc.val, func(t *testing.T) {
			for _, e := range []string{"GO_ENV", "APP_ENV", "NODE_ENV", "ENVIRONMENT", "PRODUCTION"} {
				old := os.Getenv(e)
				defer os.Setenv(e, old)
				os.Unsetenv(e)
			}
			os.Setenv(tc.env, tc.val)
			if !IsProductionMode() {
				t.Errorf("IsProductionMode() = false with %s=%s, want true", tc.env, tc.val)
			}
		})
	}
}

func TestSandbox_IsProductionMode_NotProd(t *testing.T) {
	for _, e := range []string{"GO_ENV", "APP_ENV", "NODE_ENV", "ENVIRONMENT", "PRODUCTION"} {
		old := os.Getenv(e)
		defer os.Setenv(e, old)
		os.Unsetenv(e)
	}
	os.Setenv("GO_ENV", "development")
	if IsProductionMode() {
		t.Error("IsProductionMode should be false in development")
	}
}

// ===========================================================================
// TLS — CreateSecureHTTPClient (80% → full)
// ===========================================================================

func TestSandbox_CreateSecureHTTPClient_BadConfig(t *testing.T) {
	old := os.Getenv("GO_ENV")
	defer os.Setenv("GO_ENV", old)
	os.Setenv("GO_ENV", "production")

	_, err := CreateSecureHTTPClient(TLSConfig{InsecureSkipVerify: true}, 30*time.Second)
	if err == nil {
		t.Error("CreateSecureHTTPClient should fail with InsecureSkipVerify in production")
	}
}

// ===========================================================================
// PathValidator — ValidateDir (77.8% → full)
// ===========================================================================

func TestSandbox_ValidateDir_Success(t *testing.T) {
	dir := resolvedTmpDir(t)
	v := NewPathValidator([]string{dir}, false)
	sub := filepath.Join(dir, "subdir")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := v.ValidateDir(sub); err != nil {
		t.Errorf("ValidateDir should succeed for dir under allowed: %v", err)
	}
}

func TestSandbox_ValidateDir_OutsideAllowed(t *testing.T) {
	dir1 := resolvedTmpDir(t)
	dir2 := resolvedTmpDir(t)
	v := NewPathValidator([]string{dir1}, false)
	if _, err := v.ValidateDir(dir2); err == nil {
		t.Error("ValidateDir should fail for dir outside allowed")
	}
}

func TestSandbox_ValidateDir_Nonexistent(t *testing.T) {
	dir := resolvedTmpDir(t)
	v := NewPathValidator([]string{dir}, false)
	if _, err := v.ValidateDir(filepath.Join(dir, "does-not-exist")); err == nil {
		t.Error("ValidateDir should fail for nonexistent dir")
	}
}

func TestSandbox_ValidateFile_Success(t *testing.T) {
	dir := resolvedTmpDir(t)
	v := NewPathValidator([]string{dir}, false)
	filePath := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(filePath, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := v.ValidateFile(filePath); err != nil {
		t.Errorf("ValidateFile should succeed for a file: %v", err)
	}
}

// ===========================================================================
// Redactor — AddPattern (80% → full)
// ===========================================================================

func TestSandbox_Redactor_AddPattern(t *testing.T) {
	r := NewSecretRedactor()
	if err := r.AddPattern(`test-\d+`); err != nil {
		t.Fatalf("AddPattern: %v", err)
	}

	got := r.Redact("hello test-123 world")
	if strings.Contains(got, "test-123") {
		t.Errorf("Redact should mask test-123, got %q", got)
	}
}

// Ensure io is used (readWithTimeout returns io.Reader check).
var _ io.Reader = (*strings.Reader)(nil)
