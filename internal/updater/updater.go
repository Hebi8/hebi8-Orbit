package updater

import (
	"archive/tar"
	"archive/zip"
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
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const DefaultRepo = "Hebi8/hebi8-Orbit"
const maxArchive = 512 << 20

// FetchError records an HTTP release fetch failure along with any rate-limit retry hint.
type FetchError struct {
	StatusCode int
	RetryAfter time.Duration
	Err        error
}

func (e *FetchError) Error() string { return e.Err.Error() }
func (e *FetchError) Unwrap() error { return e.Err }

type Client struct {
	HTTP       *http.Client
	BaseURL    string
	WebBaseURL string
	Repo       string

	mu     sync.Mutex
	etag   string
	latest *protocol.ReleaseInfo
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 90 * time.Second}
}

func (c *Client) baseURL() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return "https://api.github.com"
}

// An empty override selects the strict GitHub download policy.
func (c *Client) webBaseOverride() string {
	if c.WebBaseURL != "" {
		return c.WebBaseURL
	}
	return c.BaseURL
}

func (c *Client) repo() string {
	if c.Repo != "" {
		return c.Repo
	}
	return DefaultRepo
}

// CloneReleaseInfo returns a deep copy of r (including its Assets slice) so callers
// cannot race with cached release state.
func CloneReleaseInfo(r *protocol.ReleaseInfo) *protocol.ReleaseInfo {
	if r == nil {
		return nil
	}
	cp := *r
	if r.Assets != nil {
		cp.Assets = make([]protocol.ReleaseAsset, len(r.Assets))
		copy(cp.Assets, r.Assets)
	}
	return &cp
}

func parseRetryAfter(resp *http.Response, now time.Time) time.Duration {
	if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil && t.After(now) {
			return t.Sub(now)
		}
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		if resetStr := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); resetStr != "" {
			if resetUnix, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
				resetAt := time.Unix(resetUnix, 0)
				if resetAt.After(now) {
					return resetAt.Sub(now)
				}
			}
		}
	}
	return 0
}

func (c *Client) Latest(ctx context.Context) (*protocol.ReleaseInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL()+"/repos/"+c.repo()+"/releases/latest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hebi8-orbit-updater")
	req.Header.Set("Accept", "application/vnd.github+json")
	c.mu.Lock()
	etag := c.etag
	c.mu.Unlock()
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotModified {
			c.mu.Lock()
			cached := CloneReleaseInfo(c.latest)
			c.mu.Unlock()
			if cached != nil {
				cached.CheckedAt = time.Now().UnixMilli()
				return cached, nil
			}
		}
		fetchErr := &FetchError{
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp, time.Now()),
			Err:        fmt.Errorf("github releases: %s", resp.Status),
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			if rel := c.latestFromWeb(ctx); rel != nil {
				c.mu.Lock()
				c.latest = CloneReleaseInfo(rel)
				c.mu.Unlock()
				return rel, nil
			}
		}
		return nil, fetchErr
	}
	defer resp.Body.Close()
	var raw struct {
		Tag       string `json:"tag_name"`
		Published string `json:"published_at"`
		URL       string `json:"html_url"`
		Body      string `json:"body"`
		Assets    []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
			Size int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&raw); err != nil {
		return nil, err
	}
	if raw.Tag == "" {
		return nil, errors.New("release tag missing")
	}
	out := &protocol.ReleaseInfo{
		Tag:         raw.Tag,
		Version:     strings.TrimPrefix(raw.Tag, "v"),
		PublishedAt: raw.Published,
		HTMLURL:     raw.URL,
		Notes:       raw.Body,
		Assets:      make([]protocol.ReleaseAsset, 0, len(raw.Assets)),
		CheckedAt:   time.Now().UnixMilli(),
	}
	for _, a := range raw.Assets {
		out.Assets = append(out.Assets, protocol.ReleaseAsset{Name: a.Name, URL: a.URL, Size: a.Size})
		if a.Name == "SHA256SUMS.txt" {
			out.ChecksumsURL = a.URL
		}
	}
	c.mu.Lock()
	c.etag = resp.Header.Get("ETag")
	c.latest = CloneReleaseInfo(out)
	c.mu.Unlock()
	return out, nil
}

// latestFromWeb returns nil on failure so Latest preserves the API's retry hint.
func (c *Client) latestFromWeb(ctx context.Context) *protocol.ReleaseInfo {
	base := strings.TrimRight(c.webBaseOverride(), "/")
	if base == "" {
		base = "https://github.com"
	}
	releases := "/" + c.repo() + "/releases/"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+releases+"latest", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "hebi8-orbit-updater")
	hc := *c.httpClient()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return nil
	}
	// Accept only a root-relative or same-origin tag URL for this repository.
	location := strings.TrimPrefix(resp.Header.Get("Location"), base)
	tag, ok := strings.CutPrefix(location, releases+"tag/")
	if !ok || !ValidReleaseTag(tag) || strings.Contains(tag, "-") {
		return nil
	}
	download := base + releases + "download/" + tag + "/"
	checksumsURL := download + "SHA256SUMS.txt"
	sums, err := c.Download(ctx, checksumsURL)
	if err != nil {
		return nil
	}
	rel := &protocol.ReleaseInfo{
		Tag:          tag,
		Version:      strings.TrimPrefix(tag, "v"),
		HTMLURL:      base + releases + "tag/" + tag,
		ChecksumsURL: checksumsURL,
		CheckedAt:    time.Now().UnixMilli(),
	}
	for line := range strings.Lines(string(sums)) {
		name, sha, ok := parseChecksumLine(line)
		if !ok || !ValidReleaseFilename(name) || name == "SHA256SUMS.txt" {
			continue
		}
		rel.Assets = append(rel.Assets, protocol.ReleaseAsset{Name: name, URL: download + name, SHA256: sha})
	}
	if len(rel.Assets) == 0 {
		return nil
	}
	return rel
}

var (
	versionCorePattern     = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-(.+))?$`)
	gitDescribePattern     = regexp.MustCompile(`^(?:(.+)-)?(\d+)-g[0-9a-fA-F]{4,}(?:-dirty)?$`)
	semverIdentListPattern = regexp.MustCompile(`^[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*$`)
	releaseTagPattern      = regexp.MustCompile(`^v\d+\.\d+\.\d+(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	releaseFilePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	repoSegmentPattern     = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

type parsedVersion struct {
	major       int
	minor       int
	patch       int
	prerelease  []string
	postCommits int
}

func parseVersion(raw string) (parsedVersion, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedVersion{}, false
	}
	// Strip SemVer 2.0 +build metadata after validating its syntax.
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		build := s[idx+1:]
		if build == "" || !semverIdentListPattern.MatchString(build) {
			return parsedVersion{}, false
		}
		s = s[:idx]
	}
	m := versionCorePattern.FindStringSubmatch(s)
	if m == nil {
		return parsedVersion{}, false
	}
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	patch, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return parsedVersion{}, false
	}
	v := parsedVersion{major: major, minor: minor, patch: patch}
	suffix := m[4]
	if suffix != "" {
		preStr := suffix
		if gd := gitDescribePattern.FindStringSubmatch(suffix); gd != nil {
			n, err := strconv.Atoi(gd[2])
			if err != nil || n < 0 {
				return parsedVersion{}, false
			}
			v.postCommits = n
			preStr = gd[1]
		}
		if preStr != "" {
			if !semverIdentListPattern.MatchString(preStr) {
				return parsedVersion{}, false
			}
			v.prerelease = strings.Split(preStr, ".")
		}
	}
	return v, true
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

func compareNumericToken(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// CompareVersion compares two semantic versions.
// It returns (cmp, true) where cmp is -1, 0, or +1 when both inputs parse cleanly,
// and (0, false) when either input is empty or unparseable (e.g. "unknown" or a raw commit SHA).
// Build metadata (+...) is ignored for precedence, numeric prerelease tokens compare numerically,
// and git-describe post-tag builds (e.g. v0.3.2-14-gabcdef1) sort after their base tag
// without blocking upgrades to newer releases.
func CompareVersion(a, b string) (int, bool) {
	va, okA := parseVersion(a)
	vb, okB := parseVersion(b)
	if !okA || !okB {
		return 0, false
	}
	if va.major != vb.major {
		if va.major < vb.major {
			return -1, true
		}
		return 1, true
	}
	if va.minor != vb.minor {
		if va.minor < vb.minor {
			return -1, true
		}
		return 1, true
	}
	if va.patch != vb.patch {
		if va.patch < vb.patch {
			return -1, true
		}
		return 1, true
	}
	if len(va.prerelease) == 0 && len(vb.prerelease) > 0 {
		return 1, true
	}
	if len(va.prerelease) > 0 && len(vb.prerelease) == 0 {
		return -1, true
	}
	for i := 0; i < len(va.prerelease) && i < len(vb.prerelease); i++ {
		ta, tb := va.prerelease[i], vb.prerelease[i]
		if ta == tb {
			continue
		}
		numA, numB := isAllDigits(ta), isAllDigits(tb)
		switch {
		case numA && numB:
			if c := compareNumericToken(ta, tb); c != 0 {
				return c, true
			}
		case numA && !numB:
			return -1, true
		case !numA && numB:
			return 1, true
		default:
			return strings.Compare(ta, tb), true
		}
	}
	if len(va.prerelease) != len(vb.prerelease) {
		if len(va.prerelease) < len(vb.prerelease) {
			return -1, true
		}
		return 1, true
	}
	if va.postCommits != vb.postCommits {
		if va.postCommits < vb.postCommits {
			return -1, true
		}
		return 1, true
	}
	return 0, true
}

// SupportedCorePlatform reports whether a published Unix core archive exists for (goos, arch).
func SupportedCorePlatform(goos, arch string) bool {
	switch goos + "/" + arch {
	case "linux/amd64", "linux/arm64", "darwin/arm64", "darwin/amd64":
		return true
	default:
		return false
	}
}

// SupportedAppBundlePlatform reports whether the release ships a complete signed app.
func SupportedAppBundlePlatform(goos, arch string) bool {
	return goos == "darwin" && arch == "arm64"
}

func AssetName(kind, version, goos, arch string) string {
	if version == "" {
		return ""
	}
	if kind == "core" {
		switch goos + "/" + arch {
		case "linux/amd64", "linux/arm64", "darwin/arm64", "darwin/amd64":
			return "hebi8-orbit-" + version + "-" + goos + "-" + arch + ".tar.gz"
		case "windows/amd64":
			return "h8o-cli-" + version + "-windows-amd64.zip"
		default:
			return ""
		}
	}
	if kind == "desktop" {
		if SupportedAppBundlePlatform(goos, arch) {
			return "h8o-client-" + version + "-darwin-arm64.zip"
		}
		switch goos + "/" + arch {
		case "linux/amd64":
			return "h8o-client-" + version + "-linux-amd64.tar.gz"
		case "windows/amd64":
			return "h8o-client-" + version + "-windows-amd64.zip"
		default:
			return ""
		}
	}
	return ""
}

func SelectAsset(release *protocol.ReleaseInfo, kind, goos, arch string) (protocol.ReleaseAsset, error) {
	if release == nil {
		return protocol.ReleaseAsset{}, errors.New("release missing")
	}
	name := AssetName(kind, release.Tag, goos, arch)
	if name == "" {
		return protocol.ReleaseAsset{}, fmt.Errorf("no %s asset for %s/%s", kind, goos, arch)
	}
	for _, a := range release.Assets {
		if a.Name == name {
			return a, nil
		}
	}
	return protocol.ReleaseAsset{}, fmt.Errorf("asset %q unavailable", name)
}

func ValidReleaseTag(tag string) bool {
	return tag != "" && !strings.Contains(tag, "..") && releaseTagPattern.MatchString(tag)
}

func ValidReleaseFilename(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "..") && releaseFilePattern.MatchString(name)
}

func validRepo(repo string) (string, string, bool) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return "", "", false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.Contains(p, "..") || !repoSegmentPattern.MatchString(p) {
			return "", "", false
		}
	}
	return parts[0], parts[1], true
}

// TrustedReleaseURL validates an initial GitHub Release download URL for the default Orbit repository.
func TrustedReleaseURL(raw string) bool {
	return TrustedReleaseURLForBase(raw, "", DefaultRepo)
}

// TrustedReleaseURLForRepo validates an initial GitHub Release download URL for the given owner/repo.
func TrustedReleaseURLForRepo(raw, repo string) bool {
	return TrustedReleaseURLForBase(raw, "", repo)
}

// TrustedReleaseURLForBase validates an initial release download URL.
// When baseURL is empty (production), it strictly requires
// https://github.com/<owner>/<repo>/releases/download/<tag>/<filename>.
// When baseURL is non-empty (tests), scheme and host must match baseURL while still enforcing
// the exact 6-segment release path structure, tag regex, and traversal checks.
func TrustedReleaseURLForBase(raw, baseURL, repo string) bool {
	owner, repoName, ok := validRepo(repo)
	if !ok || raw == "" || strings.ContainsAny(raw, "?#%\\") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return false
	}
	if baseURL == "" {
		if u.Scheme != "https" || u.Port() != "" || strings.ToLower(u.Host) != "github.com" {
			return false
		}
	} else {
		base, err := url.Parse(baseURL)
		if err != nil || base.Scheme == "" || base.Host == "" {
			return false
		}
		if u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) {
			return false
		}
	}
	if u.RawPath != "" || u.Path != u.EscapedPath() || path.Clean(u.Path) != u.Path {
		return false
	}
	segs := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(segs) != 6 {
		return false
	}
	return segs[0] == owner &&
		segs[1] == repoName &&
		segs[2] == "releases" &&
		segs[3] == "download" &&
		ValidReleaseTag(segs[4]) &&
		ValidReleaseFilename(segs[5])
}

// TrustedRedirectURL validates a redirect target URL for release downloads.
func TrustedRedirectURL(raw string) bool {
	return TrustedRedirectURLForBase(raw, "", DefaultRepo)
}

// TrustedRedirectURLForBase validates a redirect target URL for release downloads.
func TrustedRedirectURLForBase(raw, baseURL, repo string) bool {
	if raw == "" || strings.Contains(raw, "\\") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return false
	}
	if baseURL != "" {
		if base, bErr := url.Parse(baseURL); bErr == nil && base.Scheme != "" && base.Host != "" && u.Scheme == base.Scheme && strings.EqualFold(u.Host, base.Host) {
			return TrustedReleaseURLForBase(raw, baseURL, repo)
		}
	}
	if u.Scheme != "https" || u.Port() != "" || strings.Contains(u.Host, ":") {
		return false
	}
	host := strings.ToLower(u.Host)
	if host == "github.com" {
		return TrustedReleaseURLForRepo(raw, repo)
	}
	if host == "release-assets.githubusercontent.com" || host == "objects.githubusercontent.com" {
		if strings.Contains(u.Path, "..") || strings.Contains(strings.ToLower(u.EscapedPath()), "%2e") {
			return false
		}
		return true
	}
	return false
}

// TrustedReleaseURL reports whether raw is a valid initial release URL for this client's repo and web host.
func (c *Client) TrustedReleaseURL(raw string) bool {
	return TrustedReleaseURLForBase(raw, c.webBaseOverride(), c.repo())
}

func (c *Client) Download(ctx context.Context, rawURL string) ([]byte, error) {
	return downloadWithPolicy(ctx, c.HTTP, rawURL, c.webBaseOverride(), c.repo())
}

func (c *Client) DownloadVerified(ctx context.Context, assetURL, checksumsURL, name string) ([]byte, string, error) {
	if checksumsURL == "" {
		return nil, "", errors.New("checksums URL missing")
	}
	if !c.TrustedReleaseURL(checksumsURL) || !c.TrustedReleaseURL(assetURL) {
		return nil, "", errors.New("untrusted update URL")
	}
	sums, err := c.Download(ctx, checksumsURL)
	if err != nil {
		return nil, "", err
	}
	sha, err := ChecksumFor(sums, name)
	if err != nil {
		return nil, "", err
	}
	data, err := c.Download(ctx, assetURL)
	if err != nil {
		return nil, "", err
	}
	if err = Verify(data, sha); err != nil {
		return nil, "", err
	}
	return data, sha, nil
}

func Download(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	return downloadWithPolicy(ctx, client, rawURL, "", DefaultRepo)
}

func downloadWithPolicy(ctx context.Context, client *http.Client, rawURL, baseURL, repo string) ([]byte, error) {
	if !TrustedReleaseURLForBase(rawURL, baseURL, repo) {
		return nil, errors.New("untrusted update URL")
	}
	var hc http.Client
	if client != nil {
		hc = *client
	} else {
		hc = http.Client{Timeout: 5 * time.Minute}
	}
	origRedirect := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !TrustedRedirectURLForBase(req.URL.String(), baseURL, repo) {
			return errors.New("untrusted update redirect")
		}
		if origRedirect != nil {
			return origRedirect(req, via)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hebi8-orbit-updater")
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxArchive+1))
	if err == nil && len(b) > maxArchive {
		return nil, errors.New("update asset too large")
	}
	return b, err
}

// ResolveExecutable resolves the canonical filesystem path for exe (or os.Executable() when empty)
// by evaluating symlinks. Callers should capture this once at startup so Linux /proc/self/exe
// renames to ".bak" during self-update never corrupt the executable path.
func ResolveExecutable(exe string) (string, error) {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	realPath, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return filepath.Clean(realPath), nil
}

// FindAppBundle returns the enclosing app for a canonical executable path.
func FindAppBundle(exe string) string {
	for dir := filepath.Dir(exe); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if strings.HasSuffix(dir, ".app") {
			return dir
		}
	}
	return ""
}

// InAppBundle reports whether the binary must be replaced as part of a signed bundle.
func InAppBundle(exe string) bool {
	return FindAppBundle(exe) != ""
}

func isValidSHA256Hex(sha string) bool {
	if len(sha) != 64 {
		return false
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func Verify(data []byte, sha string) error {
	sum := sha256.Sum256(data)
	if !isValidSHA256Hex(sha) || !strings.EqualFold(hex.EncodeToString(sum[:]), sha) {
		return errors.New("SHA256 mismatch")
	}
	return nil
}

func parseChecksumLine(line string) (name, sha string, ok bool) {
	fields := strings.Fields(line)
	if len(fields) != 2 || !isValidSHA256Hex(fields[0]) {
		return "", "", false
	}
	return strings.TrimPrefix(fields[1], "*"), strings.ToLower(fields[0]), true
}

// HasAssetChecksums reports whether every release artifact already has a valid digest.
func HasAssetChecksums(assets []protocol.ReleaseAsset) bool {
	found := false
	for _, asset := range assets {
		if asset.Name == "SHA256SUMS.txt" {
			continue
		}
		if !isValidSHA256Hex(asset.SHA256) {
			return false
		}
		found = true
	}
	return found
}

func ChecksumFor(content []byte, name string) (string, error) {
	for line := range strings.Lines(string(content)) {
		if file, sha, ok := parseChecksumLine(line); ok && file == name {
			return sha, nil
		}
	}
	return "", fmt.Errorf("checksum missing for %s", name)
}

func DownloadVerified(ctx context.Context, client *http.Client, assetURL, checksumsURL, name string) ([]byte, string, error) {
	if checksumsURL == "" {
		return nil, "", errors.New("checksums URL missing")
	}
	sums, err := Download(ctx, client, checksumsURL)
	if err != nil {
		return nil, "", err
	}
	sha, err := ChecksumFor(sums, name)
	if err != nil {
		return nil, "", err
	}
	data, err := Download(ctx, client, assetURL)
	if err != nil {
		return nil, "", err
	}
	if err = Verify(data, sha); err != nil {
		return nil, "", err
	}
	return data, sha, nil
}

func Extract(data []byte, name, dir string) error {
	entries := map[string][]byte{}
	if strings.HasSuffix(name, ".tar.gz") {
		gz, e := gzip.NewReader(bytes.NewReader(data))
		if e != nil {
			return e
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			h, e := tr.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				return e
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
				continue
			}
			if e = addEntry(entries, h.Name, tr, h.Size); e != nil {
				return e
			}
		}
	} else if strings.HasSuffix(name, ".zip") {
		zr, e := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if e != nil {
			return e
		}
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			if f.Mode()&os.ModeSymlink != 0 {
				return errors.New("archive symlink rejected")
			}
			rc, e := f.Open()
			if e != nil {
				return e
			}
			e = addEntry(entries, f.Name, rc, int64(f.UncompressedSize64))
			rc.Close()
			if e != nil {
				return e
			}
		}
	} else {
		return errors.New("unsupported archive")
	}
	for relPath, b := range entries {
		full := filepath.Join(dir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, b, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func addEntry(entries map[string][]byte, name string, r io.Reader, size int64) error {
	clean := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.Contains(clean, ":") || size < 0 || size > maxArchive {
		return fmt.Errorf("unsafe archive entry %q", name)
	}
	b, e := io.ReadAll(io.LimitReader(r, maxArchive+1))
	if e != nil {
		return e
	}
	if int64(len(b)) != size {
		return errors.New("archive entry size mismatch")
	}
	var total int64
	for _, entry := range entries {
		total += int64(len(entry))
	}
	if total+size > maxArchive {
		return errors.New("archive expanded size exceeds limit")
	}
	entries[clean] = b
	return nil
}

// ArchiveContainsBinary reports whether a verified .tar.gz or .zip release archive
// contains a regular file whose base name matches binName.
func ArchiveContainsBinary(data []byte, assetName, binName string) bool {
	binName = strings.TrimSpace(binName)
	if binName == "" || len(data) == 0 {
		return false
	}
	if strings.HasSuffix(assetName, ".tar.gz") {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return false
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err != nil {
				return false
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
				continue
			}
			clean := filepath.Clean(filepath.FromSlash(h.Name))
			if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				continue
			}
			if filepath.Base(clean) == binName {
				return true
			}
		}
	}
	if strings.HasSuffix(assetName, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return false
		}
		for _, f := range zr.File {
			if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
				continue
			}
			clean := filepath.Clean(filepath.FromSlash(f.Name))
			if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				continue
			}
			if filepath.Base(clean) == binName {
				return true
			}
		}
	}
	return false
}

func InstallBinaries(data []byte, assetName, dir string, names ...string) error {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if InAppBundle(filepath.Join(realDir, "h8o")) {
		return errors.New("cannot replace binaries inside a macOS app bundle")
	}
	stage, e := os.MkdirTemp(realDir, ".h8o-update-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(stage)
	if e = Extract(data, assetName, stage); e != nil {
		return e
	}
	type binary struct {
		path    string
		data    []byte
		existed bool
	}
	var binaries []binary
	for _, name := range names {
		var found string
		_ = filepath.WalkDir(stage, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Name() == name {
				found = p
			}
			return nil
		})
		if found == "" {
			return fmt.Errorf("binary %s missing", name)
		}
		b, e := os.ReadFile(found)
		if e != nil {
			return e
		}
		targetPath := filepath.Join(realDir, name)
		existed := true
		info, err := os.Lstat(targetPath)
		if errors.Is(err, os.ErrNotExist) {
			existed = false
		} else if err != nil {
			return err
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("installed binary %s is not a regular file", name)
		}
		binaries = append(binaries, binary{path: targetPath, data: b, existed: existed})
	}
	var installed []binary
	for _, item := range binaries {
		var opErr error
		if item.existed {
			opErr = Replace(item.path, item.data)
		} else {
			opErr = installNewBinary(item.path, item.data)
		}
		if opErr != nil {
			for i := len(installed) - 1; i >= 0; i-- {
				_ = os.Remove(installed[i].path)
				if installed[i].existed {
					_ = os.Rename(installed[i].path+".bak", installed[i].path)
				}
			}
			return opErr
		}
		installed = append(installed, item)
	}
	return nil
}

func installNewBinary(targetPath string, data []byte) error {
	tmp, e := os.CreateTemp(filepath.Dir(targetPath), ".h8o-new-")
	if e != nil {
		return e
	}
	defer os.Remove(tmp.Name())
	if e = tmp.Chmod(0o755); e != nil {
		tmp.Close()
		return e
	}
	if _, e = tmp.Write(data); e != nil {
		tmp.Close()
		return e
	}
	if e = tmp.Sync(); e != nil {
		tmp.Close()
		return e
	}
	if e = tmp.Close(); e != nil {
		return e
	}
	return os.Rename(tmp.Name(), targetPath)
}

func Replace(targetPath string, data []byte) error {
	info, e := os.Lstat(targetPath)
	if e != nil {
		return e
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("target %s is not a regular file", targetPath)
	}
	tmp, e := os.CreateTemp(filepath.Dir(targetPath), ".h8o-new-")
	if e != nil {
		return e
	}
	defer os.Remove(tmp.Name())
	if e = tmp.Chmod(info.Mode().Perm()); e != nil {
		tmp.Close()
		return e
	}
	if _, e = tmp.Write(data); e != nil {
		tmp.Close()
		return e
	}
	if e = tmp.Sync(); e != nil {
		tmp.Close()
		return e
	}
	if e = tmp.Close(); e != nil {
		return e
	}
	bak := targetPath + ".bak"
	if e = os.Remove(bak); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if e = os.Rename(targetPath, bak); e != nil {
		return e
	}
	if e = os.Rename(tmp.Name(), targetPath); e != nil {
		_ = os.Rename(bak, targetPath)
		return e
	}
	return nil
}
