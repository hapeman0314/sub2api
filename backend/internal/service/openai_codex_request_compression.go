package service

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// codexRequestContentEncoding is the encoding the official Codex client uses
	// for Responses request bodies sent to the ChatGPT Codex backend.
	codexRequestContentEncoding = "zstd"
	// codexRequestZstdWindowSize matches libzstd level-3 default windowLog=21 (2 MiB).
	codexRequestZstdWindowSize = 1 << 21
)

var (
	codexZstdFrameMagic        = []byte{0x28, 0xb5, 0x2f, 0xfd}
	codexZstdStreamFrameHeader = []byte{0x00, 0x58} // FHD: no FCS / non-single-segment / no checksum / no dict; Window_Descriptor 2^21
)

// codexRequestZstdEncoderPool caches lightweight level-3 zstd encoders whose
// window and flags match libzstd's streaming defaults (zstd::stream::encode_all(body, 3)).
var codexRequestZstdEncoderPool sync.Pool

func acquireCodexRequestZstdEncoder() (*zstd.Encoder, error) {
	if pooled := codexRequestZstdEncoderPool.Get(); pooled != nil {
		if enc, ok := pooled.(*zstd.Encoder); ok && enc != nil {
			return enc, nil
		}
	}
	return zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderCRC(false),
		zstd.WithWindowSize(codexRequestZstdWindowSize),
		zstd.WithSingleSegment(false),
		zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true),
	)
}

// normalizeCodexZstdFrameHeader rewrites klauspost's variable zstd frame header
// to libzstd's streaming default 6-byte header (28 b5 2f fd 00 58) while keeping
// the compressed block payload intact. Because the encoder is configured with a
// fixed 2 MiB window and no content checksum, every block offset stays within the
// declared 2 MiB window and any standard zstd decoder accepts the rewritten frame.
func normalizeCodexZstdFrameHeader(frame []byte) ([]byte, error) {
	magic := len(codexZstdFrameMagic)
	if len(frame) < magic+1 || !bytes.Equal(frame[:magic], codexZstdFrameMagic) {
		return nil, errors.New("unexpected zstd frame magic")
	}
	fhd := frame[magic]
	if fhd&0x1f != 0 {
		return nil, errors.New("unexpected zstd frame header descriptor flags")
	}
	single := fhd&(1<<5) != 0
	headerLen := 1
	if !single {
		headerLen++ // Window_Descriptor
	}
	switch fhd >> 6 { // Frame_Content_Size_flag
	case 0:
		if single {
			headerLen++
		}
	case 1:
		headerLen += 2
	case 2:
		headerLen += 4
	default:
		headerLen += 8
	}
	if len(frame) < magic+headerLen {
		return nil, errors.New("short zstd frame header")
	}
	out := make([]byte, 0, len(frame)-headerLen+len(codexZstdStreamFrameHeader))
	out = append(out, codexZstdFrameMagic...)
	out = append(out, codexZstdStreamFrameHeader...)
	return append(out, frame[magic+headerLen:]...), nil
}

// codexResponsesEndpoint is the parsed form of chatgptCodexURL.
var codexResponsesEndpoint = sync.OnceValue(func() *url.URL {
	parsed, err := url.Parse(chatgptCodexURL)
	if err != nil {
		panic(fmt.Sprintf("invalid chatgptCodexURL %q: %v", chatgptCodexURL, err))
	}
	return parsed
})

// isCodexResponsesUpstreamRequest reports whether req targets the ChatGPT Codex
// Responses endpoint itself. Sub-paths such as /compact are left unchanged.
func isCodexResponsesUpstreamRequest(req *http.Request) bool {
	if req == nil || req.URL == nil || req.Method != http.MethodPost {
		return false
	}
	endpoint := codexResponsesEndpoint()
	return strings.EqualFold(req.URL.Scheme, endpoint.Scheme) &&
		strings.EqualFold(req.URL.Host, endpoint.Host) &&
		strings.TrimSuffix(req.URL.Path, "/") == endpoint.Path
}

// applyCodexRequestCompression compresses the final body of an upstream request
// to the ChatGPT Codex Responses endpoint with zstd when the account enables it,
// as the official Codex client does when signed in with ChatGPT. It must run
// after every step that reads or rewrites the request body. Requests that
// already carry a Content-Encoding, have no body, or target other endpoints are
// left unchanged.
func applyCodexRequestCompression(req *http.Request, account *Account) error {
	if !account.IsCodexRequestCompressionEnabled() || !isCodexResponsesUpstreamRequest(req) {
		return nil
	}
	if req.GetBody == nil || strings.TrimSpace(req.Header.Get("Content-Encoding")) != "" {
		return nil
	}

	bodyReader, err := req.GetBody()
	if err != nil {
		return fmt.Errorf("read codex request body for compression: %w", err)
	}
	body, err := io.ReadAll(bodyReader)
	_ = bodyReader.Close()
	if err != nil {
		return fmt.Errorf("read codex request body for compression: %w", err)
	}
	if len(body) == 0 {
		return nil
	}

	encoder, err := acquireCodexRequestZstdEncoder()
	if err != nil {
		return fmt.Errorf("create zstd encoder: %w", err)
	}
	defer codexRequestZstdEncoderPool.Put(encoder)

	frame := encoder.EncodeAll(body, make([]byte, 0, len(body)/4+64))
	compressed, err := normalizeCodexZstdFrameHeader(frame)
	if err != nil {
		return fmt.Errorf("normalize codex zstd frame header: %w", err)
	}

	if req.Body != nil {
		_ = req.Body.Close()
	}
	req.Body = io.NopCloser(bytes.NewReader(compressed))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(compressed)), nil
	}
	req.ContentLength = int64(len(compressed))
	req.Header.Del("Content-Length")
	req.Header.Set("Content-Encoding", codexRequestContentEncoding)
	return nil
}
