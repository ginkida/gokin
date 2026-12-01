package update

import "testing"

func TestValidateUpdateDownloadURLPolicy(t *testing.T) {
	for _, rawURL := range []string{
		"https://github.com/ginkida/gokin/releases/download/v1.0.0/gokin-linux-amd64.tar.gz",
		"https://api.github.com/repos/ginkida/gokin/releases/assets/1",
		"https://release-assets.githubusercontent.com/github-production-release-asset/1",
		"https://objects.githubusercontent.com/x",
		"https://GitHub.com./x",
		"https://github.com:443/x",
	} {
		if err := validateUpdateDownloadURL(rawURL); err != nil {
			t.Errorf("%s rejected: %v", rawURL, err)
		}
	}
	for _, rawURL := range []string{
		"http://github.com/x",
		"https://github.com:8443/x",
		"https://evilgithub.com/x",
		"https://github.com.evil.example/x",
		"https://githubusercontent.com/x",
		"https://evil-githubusercontent.com/x",
		"https://user:pass@github.com/x",
		"https://127.0.0.1/x",
		"file:///etc/passwd",
		"https://gist.github.com/x",
	} {
		if err := validateUpdateDownloadURL(rawURL); err == nil {
			t.Errorf("%s accepted", rawURL)
		}
	}
}
