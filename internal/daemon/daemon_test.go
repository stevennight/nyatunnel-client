package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"nyatunnel-client/internal/logbuf"
	"nyatunnel-client/internal/update"
)

func newTestDaemon(t *testing.T) (*Daemon, *httptest.Server) {
	logs := logbuf.New(10)
	d := &Daemon{Dir: t.TempDir(), Version: "test", Log: slog.New(logs.Handler(nil)), Logs: logs}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.Handler("0123456789abcdef", func() {}))
	t.Cleanup(srv.Close)
	return d, srv
}

func call(t *testing.T, srv *httptest.Server, method, path, token, host, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	return resp.StatusCode, m
}

func TestAuthAndHostChecks(t *testing.T) {
	_, srv := newTestDaemon(t)
	if code, _ := call(t, srv, "GET", "/v1/state", "", "", ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/v1/state", "wrong-token-xxxxx", "", ""); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/v1/state", "0123456789abcdef", "evil.example:1234", ""); code != 403 {
		t.Fatalf("rebinding host: %d", code)
	}
	code, st := call(t, srv, "GET", "/v1/state", "0123456789abcdef", "", "")
	if code != 200 || st["enrolled"] != false || st["version"] != "test" {
		t.Fatalf("state: %d %v", code, st)
	}
}

func TestLinksAndNotEnrolled(t *testing.T) {
	_, srv := newTestDaemon(t)
	code, l := call(t, srv, "POST", "/v1/link", "0123456789abcdef", "", `{"url":"nyatunnel://enroll?v=1&s=tunnel.example.com&c=k7qp3xmd"}`)
	if code != 200 || l["kind"] != "enroll" || l["server"] != "https://tunnel.example.com" || l["code"] != "K7QP-3XMD" {
		t.Fatalf("link: %d %v", code, l)
	}
	if code, _ := call(t, srv, "POST", "/v1/link", "0123456789abcdef", "", `{"url":"nyatunnel://config?x=1"}`); code != 400 {
		t.Fatalf("bad link: %d", code)
	}
	if code, e := call(t, srv, "POST", "/v1/tunnels/tun_x", "0123456789abcdef", "", `{"paused":true}`); code != 409 || e["error"] != "not_enrolled" {
		t.Fatalf("update while not enrolled: %d %v", code, e)
	}
	if code, e := call(t, srv, "POST", "/v1/enroll", "0123456789abcdef", "", `{"server":"tunnel.example.com","code":"bad"}`); code != 400 || !strings.Contains(e["message"].(string), "注册码") {
		t.Fatalf("bad code: %d %v", code, e)
	}
}

func TestUpdateChannelAPIAndPersistence(t *testing.T) {
	guiAsset, _, hasGUI := update.GUIAsset("0.1.11-beta.2", false)
	payload := []byte("beta-installer")
	sum := sha256.Sum256(payload)
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), guiAsset)

	var gh *httptest.Server
	gh = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + update.Repo + "/releases/latest":
			w.Write([]byte(`{"tag_name":"v0.1.10","html_url":"https://example/v0.1.10","draft":false,"prerelease":false,"assets":[]}`))
		case "/repos/" + update.Repo + "/releases":
			fmt.Fprintf(w, `[
				{"tag_name":"v0.1.11-beta.2","html_url":"https://example/v0.1.11-beta.2","draft":false,"prerelease":true,"assets":[{"name":%q,"browser_download_url":%q},{"name":"SHA256SUMS","browser_download_url":%q}]},
				{"tag_name":"v0.1.10","html_url":"https://example/v0.1.10","draft":false,"prerelease":false,"assets":[]}
			]`, guiAsset, gh.URL+"/installer", gh.URL+"/sums")
		case "/installer":
			w.Write(payload)
		case "/sums":
			w.Write([]byte(sums))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()
	prev := update.APIBase
	update.APIBase = gh.URL
	defer func() { update.APIBase = prev }()

	dir := t.TempDir()
	logs := logbuf.New(10)
	d := &Daemon{Dir: dir, Version: "v0.1.10", Log: slog.New(logs.Handler(nil)), Logs: logs}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.Handler("0123456789abcdef", func() {}))
	defer srv.Close()

	// Unset on stable version -> smart default "stable".
	code, st := call(t, srv, "GET", "/v1/state", "0123456789abcdef", "", "")
	if code != 200 || st["updateChannel"] != "stable" {
		t.Fatalf("initial state updateChannel: %d %v", code, st)
	}
	code, upd := call(t, srv, "GET", "/v1/update", "0123456789abcdef", "", "")
	if code != 200 || upd["channel"] != "stable" || upd["latest"] != "0.1.10" || upd["newer"] != false {
		t.Fatalf("stable update check: %d %v", code, upd)
	}

	// Reject invalid channel.
	if code, e := call(t, srv, "POST", "/v1/update/channel", "0123456789abcdef", "", `{"channel":"canary"}`); code != 400 || e["error"] != "invalid_channel" {
		t.Fatalf("invalid channel: %d %v", code, e)
	}

	// Switch to beta -> persists, invalidates cache, and finds 0.1.11-beta.2.
	code, chResp := call(t, srv, "POST", "/v1/update/channel", "0123456789abcdef", "", `{"channel":"beta"}`)
	if code != 200 || chResp["channel"] != "beta" {
		t.Fatalf("set beta channel: %d %v", code, chResp)
	}
	code, upd = call(t, srv, "GET", "/v1/update", "0123456789abcdef", "", "")
	if code != 200 || upd["channel"] != "beta" || upd["latest"] != "0.1.11-beta.2" || upd["newer"] != true {
		t.Fatalf("beta update check: %d %v", code, upd)
	}

	// Download uses the configured beta channel.
	if hasGUI {
		code, dl := call(t, srv, "POST", "/v1/update/download", "0123456789abcdef", "", `{"appImage":false}`)
		if code != 200 || dl["version"] != "0.1.11-beta.2" {
			t.Fatalf("beta download: %d %v", code, dl)
		}
		if p, ok := dl["path"].(string); ok {
			defer os.Remove(p)
		}
	}

	// Smart default on prerelease build (fresh dir) -> "beta"; switching to stable never downgrades.
	betaDir := t.TempDir()
	dBeta := &Daemon{Dir: betaDir, Version: "v0.1.11-beta.1", Log: slog.New(logs.Handler(nil)), Logs: logs}
	if err := dBeta.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srvBeta := httptest.NewServer(dBeta.Handler("0123456789abcdef", func() {}))
	defer srvBeta.Close()

	code, chResp = call(t, srvBeta, "GET", "/v1/update/channel", "0123456789abcdef", "", "")
	if code != 200 || chResp["channel"] != "beta" {
		t.Fatalf("prerelease smart default channel: %d %v", code, chResp)
	}
	code, _ = call(t, srvBeta, "POST", "/v1/update/channel", "0123456789abcdef", "", `{"channel":"stable"}`)
	if code != 200 {
		t.Fatalf("switch beta->stable: %d", code)
	}
	code, upd = call(t, srvBeta, "GET", "/v1/update", "0123456789abcdef", "", "")
	if code != 200 || upd["channel"] != "stable" || upd["latest"] != "0.1.10" || upd["newer"] != false {
		t.Fatalf("beta->stable must not downgrade: %d %v", code, upd)
	}
}
