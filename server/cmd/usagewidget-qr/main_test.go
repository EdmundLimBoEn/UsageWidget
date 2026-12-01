package main

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Run the real entry point in a subprocess to capture stdout/stderr and exits.
func TestQRProcess(t *testing.T) {
	if os.Getenv("USAGEWIDGET_QR_TEST_PROCESS") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append(os.Args[:1], os.Args[i+1:]...)
			break
		}
	}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	main()
	os.Exit(0)
}

func TestTokenSources(t *testing.T) {
	const token = "test-only-token-0123456789abcdef0123456789"
	t.Setenv("USAGEWIDGET_QR_TEST_PROCESS", "1")
	t.Setenv("USAGEWIDGET_PUBLIC_URL", "")
	run := func(envToken string, args ...string) (string, string, error) {
		t.Helper()
		t.Setenv("USAGEWIDGET_TOKEN", envToken)
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestQRProcess$", "--", "-url", "https://example.test"}, args...)...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}
	for _, helpFlag := range []string{"-h", "--help"} {
		stdout, stderr, err := run(token, helpFlag)
		if err != nil || !strings.Contains(stderr, "Usage of") || !strings.Contains(stderr, "-token") {
			t.Fatal("help must succeed and describe the token flag")
		}
		if strings.Contains(stdout, token) || strings.Contains(stderr, token) {
			t.Fatal("help must not disclose the environment token")
		}
	}
	wantQR, stderr, err := run(token)
	if err != nil || wantQR == "" || strings.Contains(stderr, "deprecated") {
		t.Fatal("environment token must generate a QR without a deprecation warning")
	}
	const otherToken = "different-test-token-0123456789abcdef"
	otherQR, _, err := run(otherToken)
	if err != nil || otherQR == "" || otherQR == wantQR {
		t.Fatal("different environment tokens must generate different QRs")
	}
	for _, envToken := range []string{"", otherToken} {
		stdout, stderr, err := run(envToken, "-token", token)
		if err != nil || stdout != wantQR {
			t.Fatal("argument token must work and take precedence over the environment")
		}
		if !strings.Contains(stderr, "-token is deprecated") || !strings.Contains(stderr, "USAGEWIDGET_TOKEN") {
			t.Fatal("argument token must emit a deprecation warning to stderr")
		}
		if strings.Contains(stderr, token) {
			t.Fatal("warning must not disclose the token")
		}
	}
	_, stderr, err = run(token, "-token=")
	if err == nil || !strings.Contains(stderr, "-token is deprecated") {
		t.Fatal("an explicitly empty token argument must warn and override the environment")
	}
}

func TestHelpDoesNotPrintEnvironmentURL(t *testing.T) {
	const sentinel = "https://private-qr-help-sentinel.example.test"
	t.Setenv("USAGEWIDGET_QR_TEST_PROCESS", "1")
	t.Setenv("USAGEWIDGET_PUBLIC_URL", sentinel)
	t.Setenv("USAGEWIDGET_TOKEN", "")
	for _, helpFlag := range []string{"-h", "--help"} {
		t.Run(helpFlag, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestQRProcess$", "--", helpFlag)
			output, err := cmd.CombinedOutput()
			if err != nil || !bytes.Contains(output, []byte("Usage of")) || !bytes.Contains(output, []byte("-url")) {
				t.Fatal("help must succeed and describe the URL flag")
			}
			if bytes.Contains(output, []byte(sentinel)) {
				t.Fatal("help must not disclose the environment URL")
			}
		})
	}
}

func TestURLSources(t *testing.T) {
	const envURL = "https://env.example.test"
	const otherURL = "https://other.example.test"
	t.Setenv("USAGEWIDGET_QR_TEST_PROCESS", "1")
	t.Setenv("USAGEWIDGET_TOKEN", "test-only-token-0123456789abcdef0123456789")
	run := func(env string, args ...string) ([]byte, error) {
		t.Helper()
		t.Setenv("USAGEWIDGET_PUBLIC_URL", env)
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestQRProcess$", "--"}, args...)...)
		return cmd.Output()
	}
	want, err := run("", "-url", envURL)
	if err != nil || len(want) == 0 {
		t.Fatal("explicit URL must generate a QR")
	}
	got, err := run(envURL)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("environment URL must generate the same QR as an explicit URL")
	}
	got, err = run(otherURL, "-url", envURL)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("explicit URL must override the environment URL")
	}
	got, err = run(otherURL)
	if err != nil || len(got) == 0 || bytes.Equal(got, want) {
		t.Fatal("different environment URLs must generate different QRs")
	}
	if _, err := run(envURL, "-url="); err == nil {
		t.Fatal("explicitly empty URL must override the environment")
	}
}
