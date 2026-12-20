// Package update checks GitHub Releases for a newer client and replaces the CLI binary after
// verifying the archive against the release's SHA256SUMS.
package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Repo is where releases are published.
const Repo = "stevennight/nyatunnel-client"

// Channel selects which GitHub releases are considered when checking for updates.
type Channel string

const (
	ChannelStable Channel = "stable"
	ChannelBeta   Channel = "beta"
)

// ParseChannel validates and normalizes an update channel name ("stable" or "beta").
func ParseChannel(s string) (Channel, error) {
	switch Channel(strings.ToLower(strings.TrimSpace(s))) {
	case ChannelStable:
		return ChannelStable, nil
	case ChannelBeta:
		return ChannelBeta, nil
	default:
		return "", fmt.Errorf("无效的更新通道 %q（可选 stable 或 beta）", s)
	}
}

// DefaultChannelForVersion picks the smart default channel when the user has not explicitly set
// one: prerelease builds default to beta, stable builds (and unknown versions) default to stable.
func DefaultChannelForVersion(v string) Channel {
	if sv, ok := parseSemver(v); ok && len(sv.pre) > 0 {
		return ChannelBeta
	}
	return ChannelStable
}

type channelConfig struct {
	Channel Channel `json:"channel"`
}

func channelPath(dir string) string { return filepath.Join(dir, "update-channel.json") }

// ReadChannel loads the explicitly persisted update channel from dir. When no channel has been
// saved yet, ok is false and err is nil.
func ReadChannel(dir string) (ch Channel, ok bool, err error) {
	if dir == "" {
		return "", false, nil
	}
	b, err := os.ReadFile(channelPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var cfg channelConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return "", false, err
	}
	parsed, err := ParseChannel(string(cfg.Channel))
	if err != nil {
		return "", false, err
	}
	return parsed, true, nil
}

// WriteChannel persists the user's explicit update channel choice in dir.
func WriteChannel(dir string, ch Channel) error {
	parsed, err := ParseChannel(string(ch))
	if err != nil {
		return err
	}
	if dir == "" {
		return errors.New("config directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(channelConfig{Channel: parsed}, "", "  ")
	if err != nil {
		return err
	}
	tmp := channelPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, channelPath(dir))
}

// EffectiveChannel returns the explicitly configured channel in dir, or the smart default derived
// from currentVersion when none has been configured yet.
func EffectiveChannel(dir, currentVersion string) Channel {
	if ch, ok, err := ReadChannel(dir); err == nil && ok {
		return ch
	}
	return DefaultChannelForVersion(currentVersion)
}

// Release is a GitHub release matching a channel.
type Release struct {
	Version    string `json:"version"` // without "v"
	URL        string `json:"url"`     // release page
	Prerelease bool   `json:"prerelease,omitempty"`
	assets     map[string]string
}

// AssetURL returns the download URL of a named asset.
func (r *Release) AssetURL(name string) (string, bool) {
	u, ok := r.assets[name]
	return u, ok
}

var client = &http.Client{Timeout: 5 * time.Minute}

// APIBase can be replaced in tests.
var APIBase = "https://api.github.com"

type githubRelease struct {
	TagName    string `json:"tag_name"`
	HTMLURL    string `json:"html_url"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func (g githubRelease) toRelease(sv semver) *Release {
	r := &Release{
		Version:    strings.TrimPrefix(strings.TrimSpace(g.TagName), "v"),
		URL:        g.HTMLURL,
		Prerelease: g.Prerelease || len(sv.pre) > 0,
		assets:     map[string]string{},
	}
	for _, a := range g.Assets {
		r.assets[a.Name] = a.URL
	}
	return r
}

// Latest fetches the latest stable release.
func Latest(ctx context.Context) (*Release, error) {
	return LatestForChannel(ctx, ChannelStable)
}

// LatestForChannel fetches the latest release eligible for ch.
// On ChannelStable, only non-draft, non-prerelease releases with a stable SemVer tag are accepted.
// On ChannelBeta, all non-draft releases with valid SemVer tags (vX.Y.Z or vX.Y.Z-pre) are
// considered and the highest SemVer release is returned.
func LatestForChannel(ctx context.Context, ch Channel) (*Release, error) {
	if ch == "" {
		ch = ChannelStable
	}
	parsedCh, err := ParseChannel(string(ch))
	if err != nil {
		return nil, err
	}
	switch parsedCh {
	case ChannelStable:
		return latestStable(ctx)
	case ChannelBeta:
		return latestBeta(ctx)
	default:
		return nil, fmt.Errorf("unsupported channel %q", parsedCh)
	}
}

func latestStable(ctx context.Context) (*Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, APIBase+"/repos/"+Repo+"/releases/latest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	var body githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	sv, ok := parseSemver(body.TagName)
	if body.Draft || body.Prerelease || !ok || len(sv.pre) > 0 {
		return nil, errors.New("no stable release found")
	}
	return body.toRelease(sv), nil
}

func latestBeta(ctx context.Context) (*Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, APIBase+"/repos/"+Repo+"/releases?per_page=30", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	var list []githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}
	var best *githubRelease
	var bestSV semver
	var bestVer string
	for i := range list {
		item := &list[i]
		if item.Draft {
			continue
		}
		tag := strings.TrimSpace(item.TagName)
		if !strings.HasPrefix(tag, "v") {
			continue
		}
		sv, ok := parseSemver(tag)
		if !ok {
			continue
		}
		ver := strings.TrimPrefix(tag, "v")
		if best == nil || Newer(ver, bestVer) {
			best = item
			bestSV = sv
			bestVer = ver
		}
	}
	if best == nil {
		return nil, errors.New("no release found")
	}
	return best.toRelease(bestSV), nil
}

// Newer reports whether SemVer version a has higher precedence than b (SemVer 2.0.0, including
// prerelease identifiers). Invalid versions are never considered newer.
func Newer(a, b string) bool {
	sa, okA := parseSemver(a)
	if !okA {
		return false
	}
	sb, okB := parseSemver(b)
	if !okB {
		return true
	}
	return compareSemver(sa, sb) > 0
}

type semver struct {
	core [3]int
	pre  []string
}

func parseSemver(v string) (semver, bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return semver{}, false
	}
	// Strip optional build metadata (+...), validating it is non-empty when present.
	if base, build, hasBuild := strings.Cut(v, "+"); hasBuild {
		if build == "" {
			return semver{}, false
		}
		v = base
	}
	coreStr, preStr, hasPre := strings.Cut(v, "-")
	parts := strings.Split(coreStr, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var sv semver
	for i, p := range parts {
		if !isNumericIdent(p) {
			return semver{}, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return semver{}, false
		}
		sv.core[i] = n
	}
	if hasPre {
		if preStr == "" {
			return semver{}, false
		}
		ids := strings.Split(preStr, ".")
		for _, id := range ids {
			if id == "" || !isValidPreIdent(id) {
				return semver{}, false
			}
			// Per SemVer 2.0.0 §9, numeric prerelease identifiers must not have leading zeros.
			if isAllDigits(id) && len(id) > 1 && id[0] == '0' {
				return semver{}, false
			}
		}
		sv.pre = ids
	}
	return sv, true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isNumericIdent(s string) bool {
	if !isAllDigits(s) {
		return false
	}
	return len(s) == 1 || s[0] != '0'
}

func isValidPreIdent(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-') {
			return false
		}
	}
	return true
}

func compareSemver(a, b semver) int {
	for i := range a.core {
		if a.core[i] != b.core[i] {
			if a.core[i] > b.core[i] {
				return 1
			}
			return -1
		}
	}
	// Release without prerelease has higher precedence than one with prerelease.
	if len(a.pre) == 0 && len(b.pre) == 0 {
		return 0
	}
	if len(a.pre) == 0 {
		return 1
	}
	if len(b.pre) == 0 {
		return -1
	}
	n := len(a.pre)
	if len(b.pre) < n {
		n = len(b.pre)
	}
	for i := 0; i < n; i++ {
		ai, bi := a.pre[i], b.pre[i]
		if ai == bi {
			continue
		}
		aNum, bNum := isAllDigits(ai), isAllDigits(bi)
		switch {
		case aNum && bNum:
			if len(ai) != len(bi) {
				if len(ai) > len(bi) {
					return 1
				}
				return -1
			}
			if ai > bi {
				return 1
			}
			return -1
		case aNum && !bNum:
			// Numeric identifiers always have lower precedence than non-numeric identifiers.
			return -1
		case !aNum && bNum:
			return 1
		default:
			if ai > bi {
				return 1
			}
			return -1
		}
	}
	if len(a.pre) > len(b.pre) {
		return 1
	}
	if len(a.pre) < len(b.pre) {
		return -1
	}
	return 0
}

// CLIAsset is the archive name of this platform's CLI for a version.
func CLIAsset(version string) string {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("NyaTunnel-CLI_%s_%s_%s%s", version, runtime.GOOS, arch, ext)
}

func download(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", filepath.Base(url), resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(b)) > limit {
		return nil, errors.New("download too large")
	}
	return b, err
}

// expectedSum finds name in a SHA256SUMS file.
func expectedSum(sums []byte, name string) (string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0]), true
		}
	}
	return "", false
}

// extract returns the nyatunnel binary from a release archive.
func extract(name string, archive []byte) ([]byte, error) {
	want := "nyatunnel"
	if strings.HasSuffix(name, ".zip") {
		want += ".exe"
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if filepath.Base(f.Name) == want {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(io.LimitReader(rc, 200<<20))
			}
		}
		return nil, errors.New("binary not found in archive")
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, errors.New("binary not found in archive")
		}
		if filepath.Base(h.Name) == want && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, 200<<20))
		}
	}
}

// fetchVerified downloads a release asset and checks it against the release's SHA256SUMS.
func fetchVerified(ctx context.Context, r *Release, name string, limit int64) ([]byte, error) {
	assetURL, ok := r.AssetURL(name)
	if !ok {
		return nil, fmt.Errorf("release %s has no %s", r.Version, name)
	}
	sumsURL, ok := r.AssetURL("SHA256SUMS")
	if !ok {
		return nil, errors.New("release has no SHA256SUMS")
	}
	sums, err := download(ctx, sumsURL, 1<<20)
	if err != nil {
		return nil, err
	}
	want, ok := expectedSum(sums, name)
	if !ok {
		return nil, fmt.Errorf("SHA256SUMS does not list %s", name)
	}
	data, err := download(ctx, assetURL, limit)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != want {
		return nil, errors.New("checksum mismatch: refusing to install")
	}
	return data, nil
}

// InstallCLI downloads, verifies and installs the CLI of release r over exe.
func InstallCLI(ctx context.Context, r *Release, exe string) error {
	name := CLIAsset(r.Version)
	archive, err := fetchVerified(ctx, r, name, 200<<20)
	if err != nil {
		return err
	}
	bin, err := extract(name, archive)
	if err != nil {
		return err
	}
	return replace(exe, bin)
}

// Installer kinds of the desktop app.
const (
	KindNSIS     = "nsis"     // Windows: run passively, it replaces the installed app and restarts it
	KindDMG      = "dmg"      // macOS: opened for the user
	KindAppImage = "appimage" // Linux AppImage: replaces the running file
	KindDeb      = "deb"      // Linux package: opened with the system installer
)

// GUIAsset is this platform's desktop installer for a version. appImage tells whether the app
// runs from an AppImage (Linux).
func GUIAsset(version string, appImage bool) (name, kind string, ok bool) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64":
		return fmt.Sprintf("NyaTunnel_%s_windows_x64.exe", version), KindNSIS, true
	case "darwin/arm64":
		return fmt.Sprintf("NyaTunnel_%s_macos_arm64.dmg", version), KindDMG, true
	case "darwin/amd64":
		return fmt.Sprintf("NyaTunnel_%s_macos_x64.dmg", version), KindDMG, true
	case "linux/amd64":
		if appImage {
			return fmt.Sprintf("NyaTunnel_%s_linux_x64.AppImage", version), KindAppImage, true
		}
		return fmt.Sprintf("NyaTunnel_%s_linux_x64.deb", version), KindDeb, true
	}
	return "", "", false
}

// UpdateDir is where downloaded installers are kept; the desktop app only runs files from here.
func UpdateDir() string { return filepath.Join(os.TempDir(), "NyaTunnel-update") }

// DownloadGUI fetches and verifies this platform's installer of release r into UpdateDir and
// returns its path and kind.
func DownloadGUI(ctx context.Context, r *Release, appImage bool) (string, string, error) {
	name, kind, ok := GUIAsset(r.Version, appImage)
	if !ok {
		return "", "", fmt.Errorf("no desktop installer for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	dir := UpdateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, name)
	data, err := fetchVerified(ctx, r, name, 300<<20)
	if err != nil {
		return "", "", err
	}
	tmp := path + ".part"
	if err := os.WriteFile(tmp, data, 0o700); err != nil {
		return "", "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", "", err
	}
	return path, kind, nil
}

// replace swaps the executable. A running Windows executable cannot be overwritten but can be
// renamed, so the old one is moved aside first.
func replace(exe string, bin []byte) error {
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".nyatunnel-update-*")
	if err != nil {
		return fmt.Errorf("cannot write next to %s: %w", exe, err)
	}
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	tmp.Close()
	_ = os.Chmod(tmp.Name(), 0o755)
	old := exe + ".old"
	_ = os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), exe); err != nil {
		_ = os.Rename(old, exe)
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Remove(old)
	}
	return nil
}
