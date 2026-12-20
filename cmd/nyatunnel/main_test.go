package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nyatunnel-client/internal/shared/version"
	"nyatunnel-client/internal/update"
)

func TestRun(t *testing.T) {
	cases := []struct {
		args     []string
		code     int
		inStdout string
	}{
		{[]string{"version"}, 0, "nyatunnel "},
		{[]string{"link", "nyatunnel://enroll?v=1&s=tunnel.example.net&c=K7QP-3XMD"}, 0, "K7QP-3XMD"},
		{[]string{"link", "nyatunnel://enroll?v=9&s=tunnel.example.net&c=K7QP-3XMD"}, 1, ""},
		{[]string{"bogus"}, 2, ""},
		{nil, 2, ""},
	}
	for _, c := range cases {
		var out, errOut bytes.Buffer
		if got := run(c.args, strings.NewReader(""), &out, &errOut); got != c.code {
			t.Errorf("run(%q) = %d, want %d (stderr %q)", c.args, got, c.code, errOut.String())
		}
		if !strings.Contains(out.String(), c.inStdout) {
			t.Errorf("run(%q) stdout %q, want it to contain %q", c.args, out.String(), c.inStdout)
		}
	}
}

func TestUpdateChannelFlagAndConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + update.Repo + "/releases/latest":
			w.Write([]byte(`{"tag_name":"v0.1.10","html_url":"https://example/v0.1.10","draft":false,"prerelease":false,"assets":[]}`))
		case "/repos/" + update.Repo + "/releases":
			w.Write([]byte(`[
				{"tag_name":"v0.1.11-beta.2","html_url":"https://example/v0.1.11-beta.2","draft":false,"prerelease":true,"assets":[]},
				{"tag_name":"v0.1.10","html_url":"https://example/v0.1.10","draft":false,"prerelease":false,"assets":[]}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prevBase := update.APIBase
	prevVer := version.Version
	update.APIBase = srv.URL
	version.Version = "v0.1.10"
	defer func() {
		update.APIBase = prevBase
		version.Version = prevVer
	}()

	dir := t.TempDir()
	t.Setenv("NYATUNNEL_HOME", dir)

	// Invalid channel flag exits 2.
	var out, errOut bytes.Buffer
	if code := run([]string{"update", "--check", "--channel", "nightly"}, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Fatalf("invalid channel exit code = %d, want 2 (stderr: %s)", code, errOut.String())
	}

	// Default on stable v0.1.10 checks stable channel -> already latest.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"update", "--check"}, strings.NewReader(""), &out, &errOut); code != 0 || !strings.Contains(out.String(), "已是最新版本") {
		t.Fatalf("default stable check = %d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}

	// Explicit --channel beta finds 0.1.11-beta.2.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"update", "--check", "--channel", "beta"}, strings.NewReader(""), &out, &errOut); code != 0 || !strings.Contains(out.String(), "0.1.11-beta.2") {
		t.Fatalf("explicit beta check = %d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}

	// Persisted channel in NYATUNNEL_HOME is picked up when --channel is omitted.
	if err := update.WriteChannel(dir, update.ChannelBeta); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"update", "--check"}, strings.NewReader(""), &out, &errOut); code != 0 || !strings.Contains(out.String(), "0.1.11-beta.2") {
		t.Fatalf("persisted beta check = %d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
}
