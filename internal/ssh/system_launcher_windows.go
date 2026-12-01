//go:build windows

package ssh

func systemLauncher(_, program string) (string, error) { return program, nil }
