package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/orchivio/orchestrator/internal/httpapi"
)

func TestMain(m *testing.M) {
	os.Unsetenv(serverVar) // the machine running the tests may have a server
	os.Exit(m.Run())
}

func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func TestServerVersion(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	const ran = "9 workflows, 0 errors"
	for name, c := range map[string]struct {
		server string
		code   int
		stderr string
	}{
		"same":           {serve(t, httpapi.NewPublic(version)), 0, ""},
		"slash":          {serve(t, httpapi.NewPublic(version)) + "/", 0, ""},
		"different":      {serve(t, httpapi.NewPublic("9.9.9")), 1, "orchivio is version dev, but the server"},
		"not configured": {"", 0, "Server version not compared: no server configured, set ORCHIVIO_URL or --server\n"},
		"unreachable":    {gone.URL, 0, "Server version not compared: "},
		"older server":   {serve(t, http.NotFoundHandler()), 0, "Server version not compared: "},
		"other service":  {serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html>")) })), 0, "Server version not compared: "},
		"no scheme":      {"localhost", 0, "Server version not compared: "},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(code int, out, errOut string) {
				t.Helper()
				if code != c.code || !strings.HasPrefix(errOut, c.stderr) || (c.stderr == "") != (errOut == "") || strings.Contains(out, ran) != (c.code == 0) {
					t.Errorf("code %d\n%s%s", code, out, errOut)
				}
			}
			check(exec(t, "workflow", "check", "--server", c.server, examples))
			t.Setenv(serverVar, c.server)
			check(exec(t, "workflow", "check", examples))
		})
	}
}

func TestServerFlagWinsOverVariable(t *testing.T) {
	t.Setenv(serverVar, serve(t, httpapi.NewPublic("9.9.9")))
	if code, _, errOut := exec(t, "workflow", "check", "--server", serve(t, httpapi.NewPublic(version)), examples); code != 0 || errOut != "" {
		t.Errorf("code %d, %s", code, errOut)
	}
}

func TestServerPasswordIsNotPrinted(t *testing.T) {
	for _, h := range []http.Handler{httpapi.NewPublic("9.9.9"), http.NotFoundHandler()} {
		url := strings.Replace(serve(t, h), "http://", "http://me:hunter2@", 1)
		if _, out, errOut := exec(t, "workflow", "check", "--server", url, examples); strings.Contains(out+errOut, "hunter2") || errOut == "" {
			t.Errorf("stderr = %s", errOut)
		}
	}
}

func TestHelpHidesConfiguredServer(t *testing.T) {
	t.Setenv(serverVar, "http://me:hunter2@example.com")
	if _, out, _ := exec(t, "workflow", "check", "--help"); strings.Contains(out, "hunter2") || !strings.Contains(out, serverVar) {
		t.Errorf("help = %s", out)
	}
}

func TestHelpAndCompletionAskNoServer(t *testing.T) {
	t.Setenv(serverVar, serve(t, httpapi.NewPublic("9.9.9")))
	for _, args := range [][]string{{"--version"}, {"workflow", "--help"}, {"completion", "zsh"}, {"__complete", "workflow", "check", ""}} {
		if code, _, errOut := exec(t, args...); code != 0 || strings.Contains(errOut, "9.9.9") {
			t.Errorf("%v: code %d, %s", args, code, errOut)
		}
	}
}
