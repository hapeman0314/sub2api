package dubias

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// encodeSyntheticDetector builds a valid shared-detector-v2 binary + matching
// unified_bank.json / bundle.json for offline tests without network access.
func encodeSyntheticDetector(t *testing.T, builtAt string) (bankJSON []byte, bundleJSON []byte, detectorBin []byte) {
	t.Helper()
	const (
		dimHellinger  = dimension // 355
		dimOrdered    = 4*16 + 10 // 74
		dimFreq       = dimHellinger + dimOrdered
		dimPosKernel  = 34 * 3                 // 102
		dimSeq        = 8*6 + 64 + 100 + 5 + 3 // 220
		dimPositional = dimHellinger + dimOrdered + dimPosKernel + dimSeq
		numModels     = 2
	)

	var floats []float32
	addVec := func(v []float64) map[string]any {
		off := len(floats)
		for _, x := range v {
			floats = append(floats, float32(x))
		}
		return map[string]any{"$f32": off, "n": len(v)}
	}
	zeros := func(n int) []float64 { return make([]float64, n) }
	ones := func(n int) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = 1
		}
		return out
	}
	ms := func(n int) map[string]any {
		return map[string]any{
			"mean":  addVec(zeros(n)),
			"scale": addVec(ones(n)),
		}
	}

	// Make model-a strongly prefer low numbers (index 0..50) and model-b prefer high numbers (index 250..354).
	ldaA := zeros(dimFreq)
	ldaB := zeros(dimFreq)
	for i := 0; i < 60; i++ {
		ldaA[i] = 1.0
		ldaB[i] = -1.0
	}
	for i := 250; i < dimHellinger; i++ {
		ldaA[i] = -1.0
		ldaB[i] = 1.0
	}
	refA := zeros(dimFreq)
	refB := zeros(dimFreq)
	for i := 0; i < 60; i++ {
		refA[i] = 0.1
	}
	for i := 250; i < dimHellinger; i++ {
		refB[i] = 0.1
	}
	hCentA := zeros(dimHellinger)
	hCentB := zeros(dimHellinger)
	for i := 0; i < 60; i++ {
		hCentA[i] = 0.1
	}
	for i := 250; i < dimHellinger; i++ {
		hCentB[i] = 0.1
	}
	oCentA := zeros(dimOrdered)
	oCentB := zeros(dimOrdered)
	oCentA[0] = 1.0
	oCentB[15] = 1.0

	posWA := zeros(dimPositional)
	posWB := zeros(dimPositional)
	for i := 0; i < 60; i++ {
		posWA[i] = 1.0
		posWB[i] = -1.0
	}
	for i := 250; i < dimHellinger; i++ {
		posWA[i] = -1.0
		posWB[i] = 1.0
	}

	modelIDs := []string{"model-a", "model-b"}
	baseSHA := "base-sha-test"
	refSHA := "ref-sha-test"
	calSHA := "cal-sha-test"

	headerObj := map[string]any{
		"schema":                  detectorSchema,
		"base_sha256":             baseSHA,
		"source_reference_sha256": refSHA,
		"bank_built_at":           builtAt,
		"model_ids":               modelIDs,
		"response_counts":         addVec([]float64{100, 100}),
		"calibration_sha256":      calSHA,
		"calibration": map[string]any{
			"schema":          "shared-confidence-v2",
			"method":          "ranking-temperature",
			"tau":             2.5,
			"calibration_run": "test-run",
			"binding": map[string]any{
				"base_sha256":      baseSHA,
				"reference_sha256": refSHA,
				"model_ids":        modelIDs,
			},
		},
		"ranker": map[string]any{
			"head_params": []any{ms(dimHellinger), ms(dimOrdered)},
			"full_params": []any{ms(dimHellinger), ms(dimOrdered)},
			"lda_weights": []any{addVec(ldaA), addVec(ldaB)},
			"lda_bias":    addVec([]float64{0, 0}),
			"references": []any{
				[]any{addVec(refA)},
				[]any{addVec(refB)},
			},
			"bank": map[string]any{
				"hellinger": map[string]any{
					"feature_mean":          addVec(zeros(dimHellinger)),
					"feature_scale":         addVec(ones(dimHellinger)),
					"nuisance_basis":        []any{},
					"centroids":             []any{addVec(hCentA), addVec(hCentB)},
					"environment_centroids": []any{},
				},
				"ordered_blocks": map[string]any{
					"feature_mean":          addVec(zeros(dimOrdered)),
					"feature_scale":         addVec(ones(dimOrdered)),
					"nuisance_basis":        []any{},
					"centroids":             []any{addVec(oCentA), addVec(oCentB)},
					"environment_centroids": []any{[]any{addVec(oCentA), addVec(oCentB)}},
				},
			},
			"blend": map[string]any{
				"frequency":  0.6,
				"positional": 0.4,
			},
			"positional": map[string]any{
				"params":  []any{ms(dimHellinger), ms(dimOrdered), ms(dimPosKernel), ms(dimSeq)},
				"weights": []any{addVec(posWA), addVec(posWB)},
				"bias":    addVec([]float64{0, 0}),
			},
		},
	}

	headerBytes, err := json.Marshal(headerObj)
	require.NoError(t, err)
	paddedLen := (4 + len(headerBytes) + 3) / 4 * 4
	count := len(floats)
	bin := make([]byte, paddedLen+count*4)
	binary.LittleEndian.PutUint32(bin[:4], uint32(len(headerBytes)))
	copy(bin[4:], headerBytes)
	planes := bin[paddedLen:]
	for i, f := range floats {
		bits := math.Float32bits(f)
		planes[i] = byte(bits)
		planes[count+i] = byte(bits >> 8)
		planes[2*count+i] = byte(bits >> 16)
		planes[3*count+i] = byte(bits >> 24)
	}

	models := []bankModel{
		{ID: "model-a", DisplayName: "Model A", Family: "fam-a", FamilyName: "Family A", ResponseCount: 100},
		{ID: "model-b", DisplayName: "Model B", Family: "fam-b", FamilyName: "Family B", ResponseCount: 100},
	}
	bankJSON, err = json.Marshal(bank{BuiltAt: builtAt, Models: models})
	require.NoError(t, err)

	binSum := sha256.Sum256(bin)
	bundleObj := map[string]any{
		"schema":          dataSchema,
		"detector_schema": detectorSchema,
		"built_at":        builtAt,
		"models":          models,
		"files": map[string]any{
			detectorFile: map[string]any{
				"parts":  []string{"part-0.zst"},
				"sha256": hex.EncodeToString(binSum[:]),
			},
		},
	}
	bundleJSON, err = json.Marshal(bundleObj)
	require.NoError(t, err)
	return bankJSON, bundleJSON, bin
}

// buildModelLikeSequence generates a sequence with strong negative autocorrelation
// (oscillating around a target band) so it passes Dubias's sequence-shape gate.
func buildModelLikeSequence(lowBias bool, count int) string {
	parts := make([]string, count)
	for i := range count {
		var v int
		if lowBias {
			// Oscillate widely in [2, 58] with large jumps so autocorrelation <= -0.23.
			if i%2 == 0 {
				v = 3 + (i*7)%18
			} else {
				v = 40 + (i*5)%18
			}
		} else {
			if i%2 == 0 {
				v = 255 + (i*7)%25
			} else {
				v = 325 + (i*5)%25
			}
		}
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

func TestGenerateChallenges(t *testing.T) {
	_, err := GenerateChallenges(0)
	require.Error(t, err)
	_, err = GenerateChallenges(4)
	require.Error(t, err)

	challenges, err := GenerateChallenges(3)
	require.NoError(t, err)
	require.Len(t, challenges, 3)

	seenCounts := map[int]bool{}
	seenIDs := map[string]bool{}
	for i, ch := range challenges {
		require.GreaterOrEqual(t, ch.ExpectedCount, 292)
		require.LessOrEqual(t, ch.ExpectedCount, 332)
		require.False(t, seenCounts[ch.ExpectedCount], "expected counts must be distinct")
		seenCounts[ch.ExpectedCount] = true
		require.True(t, strings.HasPrefix(ch.ID, "probe-"+strconv.Itoa(i+1)+"-"))
		require.False(t, seenIDs[ch.ID])
		seenIDs[ch.ID] = true
		require.Contains(t, ch.Prompt, strconv.Itoa(ch.ExpectedCount))
	}
}

func TestParseNumbers(t *testing.T) {
	cases := []struct {
		in   string
		want []int
	}{
		{"", []int{}},
		{"no digits", []int{}},
		{"1, 2, 3", []int{1, 2, 3}},
		{"0 356 5 355", []int{5, 355}},
		{"007 0 000355", []int{7, 355}},
		{"1 2 x 3 4 5", []int{3, 4, 5}},
		{"1 2 x 3 4", []int{1, 2}},
		{"1 2 中 3 4 5", []int{3, 4, 5}},
		{"12345678901234567890 7", []int{7}},
		{"-3 4.5", []int{3, 4, 5}},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, ParseNumbers(tc.in), "input=%q", tc.in)
	}
	require.Equal(t, 80, MinimumNumbersFor(100))
	require.Equal(t, 165, MinimumNumbersFor(300))
}

func TestDetectorAnalyze_CalibratedPartialAndNotModel(t *testing.T) {
	bankJSON, _, detectorBin := encodeSyntheticDetector(t, "2026-12-11T00:00:00Z")
	det, err := NewDetectorFromBytes(bankJSON, detectorBin)
	require.NoError(t, err)
	require.Equal(t, "2026-12-11T00:00:00Z", det.BuiltAt())
	require.Equal(t, []string{"model-a", "model-b"}, det.KnownModels())

	// 3 valid model-a replies -> calibrated scored decision predicting model-a.
	seqA := buildModelLikeSequence(true, 300)
	resA, err := det.Analyze([]Output{
		{Text: seqA, ExpectedCount: 300},
		{Text: seqA, ExpectedCount: 300},
		{Text: seqA, ExpectedCount: 300},
	}, false)
	require.NoError(t, err)
	require.Equal(t, "scored", resA.Decision)
	require.Equal(t, "model-a", resA.Prediction)
	require.Equal(t, 3, resA.UsedOutputs)
	require.NotNil(t, resA.Probability)
	require.Greater(t, *resA.Probability, 0.5)
	require.Equal(t, "reference_calibrated", resA.ProbabilityStatus)
	require.Len(t, resA.Results, 2)

	// 3 valid model-b replies -> predicts model-b.
	seqB := buildModelLikeSequence(false, 300)
	resB, err := det.Analyze([]Output{
		{Text: seqB, ExpectedCount: 300},
		{Text: seqB, ExpectedCount: 300},
		{Text: seqB, ExpectedCount: 300},
	}, false)
	require.NoError(t, err)
	require.Equal(t, "scored", resB.Decision)
	require.Equal(t, "model-b", resB.Prediction)

	// 1 valid reply (non-strict) -> partial ranking without calibrated probability.
	partial, err := det.Analyze([]Output{{Text: seqA, ExpectedCount: 300}}, false)
	require.NoError(t, err)
	require.Equal(t, "partial", partial.Decision)
	require.Equal(t, "model-a", partial.Prediction)
	require.Nil(t, partial.Probability)

	// Strict mode with <3 valid replies -> unscorable.
	unscorable, err := det.Analyze([]Output{{Text: seqA, ExpectedCount: 300}}, true)
	require.NoError(t, err)
	require.Equal(t, "unscorable", unscorable.Decision)
	require.Empty(t, unscorable.Results)

	// Strictly ascending sequence (1, 2, 3, ..., 300) -> rejected by sequence-shape gate as not_model.
	ascending := make([]string, 300)
	for i := range ascending {
		ascending[i] = strconv.Itoa(i + 1)
	}
	ascStr := strings.Join(ascending, ", ")
	notModel, err := det.Analyze([]Output{
		{Text: ascStr, ExpectedCount: 300},
		{Text: ascStr, ExpectedCount: 300},
		{Text: ascStr, ExpectedCount: 300},
	}, false)
	require.NoError(t, err)
	require.Equal(t, "not_model", notModel.Decision)
	require.NotNil(t, notModel.Sequence)
	require.False(t, notModel.Sequence.ModelLike)
	require.Empty(t, notModel.Results)

	// Invalid outputs rejected.
	_, err = det.Analyze(nil, false)
	require.Error(t, err)
	_, err = det.Analyze([]Output{{Text: seqA, ExpectedCount: 0}}, false)
	require.Error(t, err)
}

func TestLoadFromLocalDirAndHTTPCache(t *testing.T) {
	bankJSON, bundleJSON, detectorBin := encodeSyntheticDetector(t, "2026-12-11T01:02:03Z")

	// 1) Local directory load (offline, zero network).
	localDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "unified_bank.json"), bankJSON, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, detectorFile), detectorBin, 0o644))
	dLocal, err := Load(context.Background(), LoadOptions{Sources: []string{localDir}})
	require.NoError(t, err)
	require.Equal(t, []string{"model-a", "model-b"}, dLocal.KnownModels())

	// 2) HTTP load with zstd-compressed chunk + cache file persistence + zero-network cache hit.
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	compressed := enc.EncodeAll(detectorBin, nil)
	_ = enc.Close()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/bundle.json":
			_, _ = w.Write(bundleJSON)
		case "/chunks/part-0.zst":
			_, _ = w.Write(compressed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "dubias", "data.bin")
	dHTTP, err := Load(context.Background(), LoadOptions{
		Sources:    []string{srv.URL + "/"},
		Cache:      cachePath,
		TTL:        time.Hour,
		HTTPClient: srv.Client(),
	})
	require.NoError(t, err)
	require.Equal(t, "2026-12-11T01:02:03Z", dHTTP.BuiltAt())
	require.Equal(t, int32(2), hits.Load())

	// Second load must hit cache immediately without any HTTP calls.
	dCached, err := Load(context.Background(), LoadOptions{
		Sources:    []string{"http://127.0.0.1:1/unreachable/"},
		Cache:      cachePath,
		TTL:        time.Hour,
		HTTPClient: srv.Client(),
	})
	require.NoError(t, err)
	require.Equal(t, dHTTP.BuiltAt(), dCached.BuiltAt())
	require.Equal(t, int32(2), hits.Load())

	// 3) Corrupted/mismatched SHA256 must fail Load and not cache bad bytes.
	tamperedBundle := strings.Replace(string(bundleJSON), `"sha256":"`, `"sha256":"deadbeef`, 1)
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bundle.json":
			_, _ = w.Write([]byte(tamperedBundle))
		case "/chunks/part-0.zst":
			_, _ = w.Write(compressed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer badSrv.Close()

	_, err = Load(context.Background(), LoadOptions{
		Sources:    []string{badSrv.URL + "/"},
		Cache:      filepath.Join(t.TempDir(), "dubias", "bad.bin"),
		TTL:        time.Hour,
		HTTPClient: badSrv.Client(),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "sha256 mismatch")
}

func TestFloatTableOverflowGuard(t *testing.T) {
	tbl := &floatTable{floats: []float64{1, 2, 3, 4}}
	// Signed int overflow: math.MaxInt + 10 wraps negative if added naively.
	got := tbl.vec(f32Ref{offset: math.MaxInt, n: 10})
	require.Nil(t, got)
	require.Error(t, tbl.err)

	tbl2 := &floatTable{floats: []float64{1, 2, 3, 4}}
	got2 := tbl2.vec(f32Ref{offset: 2, n: math.MaxInt})
	require.Nil(t, got2)
	require.Error(t, tbl2.err)

	// Valid edge slice still succeeds.
	tbl3 := &floatTable{floats: []float64{10, 20, 30}}
	require.Equal(t, []float64{20, 30}, tbl3.vec(f32Ref{offset: 1, n: 2}))
	require.NoError(t, tbl3.err)
}

func TestTokenizerBankAndAdaptiveProbe(t *testing.T) {
	bank, err := DefaultTokenizerBank()
	require.NoError(t, err)
	require.Greater(t, len(bank.Probes), 10)
	require.Greater(t, len(bank.Classes), 5)

	// Pick a known OpenAI / o200k-like class from the embedded bank if present, else first class.
	targetIdx := 0
	claimedModel := "gpt-5.4"
	if expected, _, _, ok := ExpectedTokenizerClasses(bank, claimedModel); ok && len(expected) > 0 {
		for i, cls := range bank.Classes {
			if cls.ID == expected[0] {
				targetIdx = i
				break
			}
		}
	}
	target := bank.Classes[targetIdx]

	// Build a reverse lookup from wrapped prompt -> expected token count for target class.
	const overhead = 24
	promptToTokens := map[string]int{
		bank.WrapProbe(""): overhead,
	}
	for j, probe := range bank.Probes {
		promptToTokens[bank.WrapProbe(probe.Text)] = overhead + target.Counts[j]
	}

	var calls atomic.Int32
	res := RunTokenizerProbe(context.Background(), bank, claimedModel, 4, 12, func(_ context.Context, prompt string) (int, string, error) {
		calls.Add(1)
		tok, ok := promptToTokens[prompt]
		require.True(t, ok, "unexpected prompt sent")
		return tok, claimedModel, nil
	})
	require.Empty(t, res.Error)
	require.False(t, res.BaselineDrift)
	require.NotNil(t, res.Posterior)
	require.NotNil(t, res.Verdict)
	require.Equal(t, "exact", res.Verdict.Kind)
	require.Equal(t, target.ID, res.Verdict.Top.ID)
	require.Greater(t, res.Verdict.Confidence, 0.9)
	require.Greater(t, calls.Load(), int32(3))
	if res.Verdict.Claim != nil {
		require.Equal(t, "consistent", res.Verdict.Claim.Status)
	}
}
