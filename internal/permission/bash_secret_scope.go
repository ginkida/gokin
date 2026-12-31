package permission

// sensitiveInvocationPaths returns the credential-like files a call would show
// to the model. For bash it covers programs that print or send file contents.
// That is the same confirmation floor the read tool has, not a boundary: a
// script can read files in ways no command-line inspection sees. A path-scoped
// Read(...) run rule covers the same file read through bash.
func sensitiveInvocationPaths(tool string, args map[string]any, workDir string, allow []string) []string {
	if tool != "bash" {
		return sensitiveReadPaths(tool, args, workDir)
	}
	paths := sensitiveBashReads(args, workDir)
	if sensitiveReadRunAllowed(allow, "read", paths, workDir) {
		return nil
	}
	return paths
}
