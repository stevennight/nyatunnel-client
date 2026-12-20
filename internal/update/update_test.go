package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func archiveFor(t *testing.T, name string, bin []byte) []byte {
	var buf bytes.Buffer
	dir := strings.TrimSuffix(strings.TrimSuffix(name, ".zip"), ".tar.gz")
	if strings.HasSuffix(name, ".zip") {
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create(dir + "/nyatunnel.exe")
		w.Write(bin)
		zw.Close()
		return buf.Bytes()
	}
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: dir + "/nyatunnel", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg})
	tw.Write(bin)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestInstallCLI(t *testing.T) {
	name := CLIAsset("9.9.9")
	archive := archiveFor(t, name, []byte("new binary"))
	sum := sha256.Sum256(archive)
	good := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), name)
	sums := good
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + Repo + "/releases/latest":
			fmt.Fprintf(w, `{"tag_name":"v9.9.9","html_url":"https://example/r","assets":[{"name":%q,"browser_download_url":%q},{"name":"SHA256SUMS","browser_download_url":%q}]}`,
				name, "http://"+r.Host+"/a", "http://"+r.Host+"/sums")
		case "/a":
			w.Write(archive)
		case "/sums":
			w.Write([]byte(sums))
		}
	}))
	defer srv.Close()
	APIBase = srv.URL
	defer func() { APIBase = "https://api.github.com" }()

	r, err := Latest(context.Background())
	if err != nil || r.Version != "9.9.9" || !Newer(r.Version, "0.1.0") || Newer("0.1.0-dev", "0.1.0") {
		t.Fatalf("latest: %+v %v", r, err)
	}
	exe := filepath.Join(t.TempDir(), "nyatunnel")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	os.WriteFile(exe, []byte("old binary"), 0o755)

	sums = strings.Repeat("0", 64) + "  " + name + "\n"
	if err := InstallCLI(context.Background(), r, exe); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("tampered archive installed: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old binary" {
		t.Fatal("binary replaced despite checksum mismatch")
	}
	sums = good
	if err := InstallCLI(context.Background(), r, exe); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new binary" {
		t.Fatalf("binary not replaced: %q", b)
	}
}

func TestDownloadGUI(t *testing.T) {
	name, kind, ok := GUIAsset("9.9.9", false)
	if !ok {
		t.Skip("no desktop installer for this platform")
	}
	payload := []byte("installer bytes")
	sum := sha256.Sum256(payload)
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), name)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/i":
			w.Write(payload)
		case "/sums":
			w.Write([]byte(sums))
		}
	}))
	defer srv.Close()
	r := &Release{Version: "9.9.9", assets: map[string]string{name: srv.URL + "/i", "SHA256SUMS": srv.URL + "/sums"}}
	path, gotKind, err := DownloadGUI(context.Background(), r, false)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	if gotKind != kind || filepath.Dir(path) != UpdateDir() || filepath.Base(path) != name {
		t.Fatalf("got %s %s", path, gotKind)
	}
	if b, _ := os.ReadFile(path); string(b) != string(payload) {
		t.Fatal("wrong content")
	}
	sums = strings.Repeat("1", 64) + "  " + name + "\n"
	if _, _, err := DownloadGUI(context.Background(), r, false); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("tampered installer accepted: %v", err)
	}
}

func TestNewerSemVer(t *testing.T) {
	// Strictly ascending SemVer 2.0.0 precedence chain.
	ordered := []string{
		"0.1.10",
		"0.1.11-alpha.1",
		"0.1.11-beta.1",
		"0.1.11-beta.2",
		"0.1.11-beta.10",
		"0.1.11-rc.1",
		"0.1.11",
		"0.1.12-beta.1",
		"1.0.0-1",
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0",
	}
	for i := 0; i < len(ordered); i++ {
		if Newer(ordered[i], ordered[i]) {
			t.Errorf("Newer(%q, %q) = true, want false", ordered[i], ordered[i])
		}
		for j := i + 1; j < len(ordered); j++ {
			if !Newer(ordered[j], ordered[i]) {
				t.Errorf("Newer(%q, %q) = false, want true", ordered[j], ordered[i])
			}
			if Newer(ordered[i], ordered[j]) {
				t.Errorf("Newer(%q, %q) = true, want false", ordered[i], ordered[j])
			}
		}
	}

	// Explicit Beta -> Stable non-downgrade checks and edge cases.
	cases := []struct {
		a, b string
		want bool
	}{
		{"0.1.10", "0.1.11-beta.1", false},
		{"v0.1.11-beta.10", "v0.1.11-beta.2", true},
		{"v0.1.11", "v0.1.11-beta.1", true},
		{"0.1.11+build.2", "0.1.11+build.1", false},
		{"0.1.0-dev", "0.1.0", false},
		{"0.1.0", "0.1.0-dev", true},
		{"bogus", "0.1.0", false},
		{"0.1.0", "bogus", true},
		{"0.1.11-beta.01", "0.1.11-beta.1", false}, // leading zero in numeric pre-id is invalid SemVer
	}
	for _, tc := range cases {
		if got := Newer(tc.a, tc.b); got != tc.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestChannelSmartDefaultAndPersistence(t *testing.T) {
	if got := DefaultChannelForVersion("0.1.11"); got != ChannelStable {
		t.Fatalf("stable version default = %q, want stable", got)
	}
	if got := DefaultChannelForVersion("v0.1.11"); got != ChannelStable {
		t.Fatalf("v-prefixed stable version default = %q, want stable", got)
	}
	if got := DefaultChannelForVersion("0.1.11-beta.1"); got != ChannelBeta {
		t.Fatalf("beta version default = %q, want beta", got)
	}
	if got := DefaultChannelForVersion("v0.1.12-rc.1"); got != ChannelBeta {
		t.Fatalf("rc version default = %q, want beta", got)
	}
	if got := DefaultChannelForVersion("test"); got != ChannelStable {
		t.Fatalf("non-semver default = %q, want stable", got)
	}

	if ch, err := ParseChannel("  BETA "); err != nil || ch != ChannelBeta {
		t.Fatalf("ParseChannel beta = %q, %v", ch, err)
	}
	if ch, err := ParseChannel("stable"); err != nil || ch != ChannelStable {
		t.Fatalf("ParseChannel stable = %q, %v", ch, err)
	}
	if _, err := ParseChannel("nightly"); err == nil {
		t.Fatal("expected error for invalid channel")
	}

	dir := t.TempDir()
	if _, ok, err := ReadChannel(dir); err != nil || ok {
		t.Fatalf("unset ReadChannel = ok:%v err:%v", ok, err)
	}
	if got := EffectiveChannel(dir, "0.1.11"); got != ChannelStable {
		t.Fatalf("unset stable effective = %q", got)
	}
	if got := EffectiveChannel(dir, "0.1.11-beta.1"); got != ChannelBeta {
		t.Fatalf("unset beta effective = %q", got)
	}

	if err := WriteChannel(dir, ChannelBeta); err != nil {
		t.Fatalf("WriteChannel beta: %v", err)
	}
	if got := EffectiveChannel(dir, "0.1.11"); got != ChannelBeta {
		t.Fatalf("persisted beta effective = %q", got)
	}
	if err := WriteChannel(dir, ChannelStable); err != nil {
		t.Fatalf("WriteChannel stable: %v", err)
	}
	if got := EffectiveChannel(dir, "0.1.11-beta.1"); got != ChannelStable {
		t.Fatalf("persisted stable effective on beta build = %q", got)
	}
}

func TestLatestForChannel(t *testing.T) {
	stableJSON := `{"tag_name":"v0.1.10","html_url":"https://example/v0.1.10","draft":false,"prerelease":false,"assets":[]}`
	listJSON := `[
		{"tag_name":"v0.1.12-beta.1","html_url":"https://example/draft","draft":true,"prerelease":true,"assets":[]},
		{"tag_name":"nightly","html_url":"https://example/nightly","draft":false,"prerelease":true,"assets":[]},
		{"tag_name":"v0.1.11-beta.2","html_url":"https://example/v0.1.11-beta.2","draft":false,"prerelease":true,"assets":[]},
		{"tag_name":"v0.1.11-beta.10","html_url":"https://example/v0.1.11-beta.10","draft":false,"prerelease":true,"assets":[]},
		{"tag_name":"v0.1.10","html_url":"https://example/v0.1.10","draft":false,"prerelease":false,"assets":[]}
	]`
	var sawPerPage string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + Repo + "/releases/latest":
			w.Write([]byte(stableJSON))
		case "/repos/" + Repo + "/releases":
			sawPerPage = r.URL.Query().Get("per_page")
			w.Write([]byte(listJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	prev := APIBase
	APIBase = srv.URL
	defer func() { APIBase = prev }()

	r, err := LatestForChannel(context.Background(), ChannelStable)
	if err != nil || r.Version != "0.1.10" || r.Prerelease {
		t.Fatalf("stable release = %+v %v", r, err)
	}

	r, err = LatestForChannel(context.Background(), ChannelBeta)
	if err != nil || r.Version != "0.1.11-beta.10" || !r.Prerelease || sawPerPage != "30" {
		t.Fatalf("beta release = %+v %v (per_page=%q)", r, err, sawPerPage)
	}

	// Stable channel must reject prerelease flags and prerelease tags.
	for _, bad := range []string{
		`{"tag_name":"v0.1.11","draft":true,"prerelease":false}`,
		`{"tag_name":"v0.1.11","draft":false,"prerelease":true}`,
		`{"tag_name":"v0.1.11-beta.1","draft":false,"prerelease":false}`,
	} {
		stableJSON = bad
		if _, err := LatestForChannel(context.Background(), ChannelStable); err == nil {
			t.Fatalf("stable channel accepted %s", bad)
		}
	}

	// When a stable release is higher than any beta, beta channel returns that stable release.
	listJSON = `[
		{"tag_name":"v0.1.11","html_url":"https://example/v0.1.11","draft":false,"prerelease":false,"assets":[]},
		{"tag_name":"v0.1.11-beta.10","html_url":"https://example/v0.1.11-beta.10","draft":false,"prerelease":true,"assets":[]}
	]`
	r, err = LatestForChannel(context.Background(), ChannelBeta)
	if err != nil || r.Version != "0.1.11" || r.Prerelease {
		t.Fatalf("beta channel with newer stable = %+v %v", r, err)
	}
}

func TestPrereleaseAssetNames(t *testing.T) {
	cli := CLIAsset("0.1.11-beta.2")
	if !strings.Contains(cli, "NyaTunnel-CLI_0.1.11-beta.2_") {
		t.Fatalf("unexpected CLI asset name: %q", cli)
	}
	if name, _, ok := GUIAsset("0.1.11-beta.2", false); ok {
		if !strings.HasPrefix(name, "NyaTunnel_0.1.11-beta.2_") {
			t.Fatalf("unexpected GUI asset name: %q", name)
		}
	}
}
