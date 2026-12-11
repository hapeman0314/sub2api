package dubias

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// DefaultDataURLs are the published Dubias reference-data origins tried in order.
var DefaultDataURLs = []string{
	"https://lm.ikale.io/data/",
	"https://cdn.jsdmirror.com/npm/lmfpd-data@latest/",
}

const (
	dataSchema           = "lmfpd-data-v1"
	detectorSchema       = "shared-detector-v2"
	detectorFile         = "shared_detector.bin"
	maxDownloadedBytes   = 32 << 20 // 32 MiB safety cap for downloaded bundle/detector chunks
	defaultBundleTimeout = 15 * time.Second
	defaultChunkTimeout  = 120 * time.Second
)

type bankModel struct {
	ID            string  `json:"id"`
	DisplayName   string  `json:"display_name"`
	Family        string  `json:"family"`
	FamilyName    string  `json:"family_name"`
	ResponseCount float64 `json:"response_count"`
}

// bank holds the fields scoring reads. bundle.json repeats them at its top level.
type bank struct {
	BuiltAt string      `json:"built_at"`
	Models  []bankModel `json:"models"`
}

type bundle struct {
	bank
	Schema         any `json:"schema"`
	DetectorSchema any `json:"detector_schema"`
	Files          map[string]struct {
		Parts  []string `json:"parts"`
		SHA256 string   `json:"sha256"`
	} `json:"files"`
}

func newDetector(b *bank, det *detector) (*Detector, error) {
	matches := b != nil && det != nil && b.Models != nil && det.schema == detectorSchema && b.BuiltAt == det.bankBuiltAt &&
		len(b.Models) == len(det.modelIDs) && len(det.responseCounts) == len(det.modelIDs)
	for i := 0; matches && i < len(b.Models); i++ {
		matches = b.Models[i].ID == det.modelIDs[i] && b.Models[i].ResponseCount == det.responseCounts[i]
	}
	if !matches {
		return nil, errors.New("dubias: reference bank does not match its detector")
	}
	return &Detector{bank: b, detector: det}, nil
}

// NewDetectorFromBytes constructs a Detector directly from unified_bank.json (or
// bundle.json) and shared_detector.bin bytes without disk or network access.
func NewDetectorFromBytes(bankBytes, detectorBytes []byte) (*Detector, error) {
	var b bank
	if err := json.Unmarshal(bankBytes, &b); err != nil {
		return nil, fmt.Errorf("dubias: parse bank json: %w", err)
	}
	det, err := decodeDetector(detectorBytes)
	if err != nil {
		return nil, fmt.Errorf("dubias: decode detector: %w", err)
	}
	return newDetector(&b, det)
}

// readDir reads unified_bank.json and shared_detector.bin from a local directory.
func readDir(dir string) (*Detector, error) {
	bankPath, detectorPath := filepath.Join(dir, "unified_bank.json"), filepath.Join(dir, detectorFile)
	bankData, err := os.ReadFile(bankPath)
	if err != nil {
		return nil, fmt.Errorf("dubias: cannot read %s: %w", bankPath, err)
	}
	detectorData, err := os.ReadFile(detectorPath)
	if err != nil {
		return nil, fmt.Errorf("dubias: cannot read %s: %w", detectorPath, err)
	}
	return NewDetectorFromBytes(bankData, detectorData)
}

type cacheEntry struct {
	detector  *Detector
	version   string
	checkedAt time.Time
}

// readCache reads the cache file: u32 LE length of bundle.json, bundle.json, then shared_detector.bin.
func readCache(path string) *cacheEntry {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 4 {
		return nil
	}
	length := uint64(binary.LittleEndian.Uint32(data))
	if 4+length > uint64(len(data)) {
		return nil
	}
	var b bundle
	if json.Unmarshal(data[4:4+length], &b) != nil {
		return nil
	}
	file, ok := b.Files[detectorFile]
	if !ok {
		return nil
	}
	det, err := decodeDetector(data[4+length:])
	if err != nil {
		return nil
	}
	d, err := newDetector(&b.bank, det)
	if err != nil {
		return nil
	}
	return &cacheEntry{detector: d, version: file.SHA256, checkedAt: info.ModTime()}
}

// writeCache is best effort: a failed write only means the next load downloads again.
func writeCache(path string, bundleBytes, detectorBytes []byte) {
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	staging := path + ".tmp-" + hex.EncodeToString(random)
	content := make([]byte, 4, 4+len(bundleBytes)+len(detectorBytes))
	binary.LittleEndian.PutUint32(content, uint32(len(bundleBytes)))
	content = append(append(content, bundleBytes...), detectorBytes...)
	if os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	if os.WriteFile(staging, content, 0o644) != nil || os.Rename(staging, path) != nil {
		_ = os.Remove(staging)
	}
}

// DefaultCachePath returns data/dubias/data.bin when writable, falling back to
// <os.TempDir()>/sub2api-dubias/data.bin.
func DefaultCachePath() string {
	preferredDir := filepath.Join("data", "dubias")
	if canUseCacheDir(preferredDir) {
		return filepath.Join(preferredDir, "data.bin")
	}
	return filepath.Join(os.TempDir(), "sub2api-dubias", "data.bin")
}

func canUseCacheDir(dir string) bool {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	probe, err := os.CreateTemp(dir, ".write-check-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return true
}

var defaultDataClient = &http.Client{}

func download(ctx context.Context, client *http.Client, rawURL string, timeout time.Duration) ([]byte, error) {
	if client == nil {
		client = defaultDataClient
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadedBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDownloadedBytes {
		return nil, errors.New("downloaded payload exceeds size limit")
	}
	return data, nil
}

func jsString(v any) string {
	if v == nil {
		return "undefined"
	}
	return fmt.Sprint(v)
}

func refreshFrom(ctx context.Context, client *http.Client, source, cachePath, cachedVersion string) (*Detector, error) {
	if !strings.HasSuffix(source, "/") {
		source += "/"
	}
	bundleBytes, err := download(ctx, client, source+"bundle.json", defaultBundleTimeout)
	if err != nil {
		return nil, err
	}
	var b bundle
	if err := json.Unmarshal(bundleBytes, &b); err != nil {
		return nil, err
	}
	if b.Schema != dataSchema || b.DetectorSchema != detectorSchema {
		return nil, fmt.Errorf("data schema %s/%s is not supported by this dubias version",
			jsString(b.Schema), jsString(b.DetectorSchema))
	}
	file, ok := b.Files[detectorFile]
	if !ok {
		return nil, errors.New("bundle.json does not list " + detectorFile)
	}
	if cachedVersion != "" && file.SHA256 == cachedVersion {
		now := time.Now()
		_ = os.Chtimes(cachePath, now, now)
		return nil, nil
	}
	var compressed []byte
	for _, part := range file.Parts {
		chunk, err := download(ctx, client, source+"chunks/"+part, defaultChunkTimeout)
		if err != nil {
			return nil, err
		}
		compressed = append(compressed, chunk...)
		if len(compressed) > maxDownloadedBytes {
			return nil, errors.New("combined detector chunks exceed size limit")
		}
	}
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
	if err != nil {
		return nil, err
	}
	detectorBytes, err := decoder.DecodeAll(compressed, nil)
	decoder.Close()
	if err != nil {
		return nil, err
	}
	if expectedSHA := strings.TrimSpace(file.SHA256); expectedSHA != "" {
		sumUncompressed := sha256.Sum256(detectorBytes)
		sumCompressed := sha256.Sum256(compressed)
		if !strings.EqualFold(hex.EncodeToString(sumUncompressed[:]), expectedSHA) &&
			!strings.EqualFold(hex.EncodeToString(sumCompressed[:]), expectedSHA) {
			return nil, errors.New("detector sha256 mismatch")
		}
	}
	det, err := decodeDetector(detectorBytes)
	if err != nil {
		return nil, err
	}
	d, err := newDetector(&b.bank, det)
	if err != nil {
		return nil, err
	}
	writeCache(cachePath, bundleBytes, detectorBytes)
	return d, nil
}

func refresh(ctx context.Context, client *http.Client, sources []string, cachePath, cachedVersion string) (*Detector, error) {
	failures := make([]string, 0, len(sources))
	for _, source := range sources {
		d, err := refreshFrom(ctx, client, source, cachePath, cachedVersion)
		if err == nil {
			return d, nil
		}
		failures = append(failures, source+" ("+err.Error()+")")
	}
	return nil, errors.New("dubias: cannot download reference data from " + strings.Join(failures, ", "))
}

func isURL(source string) bool {
	lower := strings.ToLower(strings.TrimSpace(source))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// Load returns a Detector for the reference data.
//
// A single source that is not an http(s) URL is treated as a local directory
// containing unified_bank.json and shared_detector.bin (no cache, no network).
// For URLs, Load serves from the cache file when present (stale-while-revalidate)
// and downloads synchronously only when no usable cache exists.
func Load(ctx context.Context, options LoadOptions) (*Detector, error) {
	sources := options.Sources
	if len(sources) == 0 {
		sources = DefaultDataURLs
	}
	if len(sources) == 1 && !isURL(sources[0]) {
		return readDir(sources[0])
	}
	cachePath := strings.TrimSpace(options.Cache)
	if cachePath == "" {
		cachePath = DefaultCachePath()
	}
	ttl := options.TTL
	if ttl == 0 {
		ttl = 24 * time.Hour
	}
	cached := readCache(cachePath)
	if cached == nil {
		return refresh(ctx, options.HTTPClient, sources, cachePath, "")
	}
	if time.Since(cached.checkedAt) >= ttl {
		client := options.HTTPClient
		go func() {
			defer func() {
				_ = recover()
			}()
			bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_, _ = refresh(bgCtx, client, sources, cachePath, cached.version)
		}()
	}
	return cached.detector, nil
}
