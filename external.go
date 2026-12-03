package main

import (
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"

	"github.com/atotto/clipboard"
)

// These are variables so tests can verify the UI actions without touching the
// real clipboard or launching a browser.
var clipboardWrite = clipboard.WriteAll
var openURL = openURLDefault

func checkHTTPURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("only http and https URLs are supported")
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("URL has no host")
	}
	return sanitizeText(raw), nil
}

func openURLDefault(raw string) error {
	target, err := checkHTTPURL(raw)
	if err != nil {
		return err
	}

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	go func() {
		_ = cmd.Run() // fire and forget; don't hold up the UI
	}()
	return nil
}
