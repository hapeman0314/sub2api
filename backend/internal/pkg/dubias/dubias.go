// Package dubias implements the Ikaleio/dubias (lmfpd) LLM number-distribution
// fingerprint detector and Bayesian open-set tokenizer probe.
//
// Core scoring, binary detector codec, challenge generation, and reference-data
// caching are adapted from https://github.com/Ikaleio/dubias (MIT License; see
// LICENSE.dubias).
package dubias

import (
	"errors"
	"net/http"
	"time"
)

// Output is one model reply and the number count its challenge asked for.
type Output struct {
	Text          string `json:"text"`
	ExpectedCount int    `json:"expected_count"`
}

// Challenge is one prompt sent to the model.
type Challenge struct {
	ID            string `json:"id"`
	ExpectedCount int    `json:"expected_count"`
	Prompt        string `json:"prompt"`
}

// API selects the upstream request format.
type API string

const (
	APIResponses       API = "responses"
	APIChatCompletions API = "chat_completions"
	APIMessages        API = "messages"
	APIGemini          API = "gemini"
)

// AnalysisResult is one candidate model in the reference bank.
type AnalysisResult struct {
	Model       string   `json:"model"`
	DisplayName string   `json:"display_name"`
	Family      string   `json:"family"`
	FamilyName  string   `json:"family_name"`
	Score       float64  `json:"score"`
	Probability *float64 `json:"probability"`
}

// Diagnostic describes how one output was parsed.
type Diagnostic struct {
	Index              int  `json:"index"`
	ParsedNumbers      int  `json:"parsed_numbers"`
	MinimumNumbers     int  `json:"minimum_numbers"`
	Accepted           bool `json:"accepted"`
	RawOutOfRangeCount int  `json:"raw_out_of_range_count"`
}

// Sequence summarizes how consecutive numbers change across the accepted outputs.
type Sequence struct {
	Autocorrelation float64 `json:"autocorrelation"`
	SmallStepShare  float64 `json:"small_step_share"`
	ModelLike       bool    `json:"model_like"`
}

// Calibration identifies the temperature calibration behind the probabilities.
type Calibration struct {
	Method string  `json:"method"`
	Run    string  `json:"run"`
	Tau    float64 `json:"tau"`
	SHA256 *string `json:"sha256"`
}

// ModelVersion identifies the detector artifact.
type ModelVersion struct {
	BaseSHA256 string `json:"base_sha256"`
}

// Evidence explains the scoring decision.
type Evidence struct {
	Insufficient bool     `json:"insufficient"`
	Label        string   `json:"label"`
	Reason       string   `json:"reason"`
	Threshold    *float64 `json:"threshold"`
	Method       string   `json:"method"`
}

// Analysis is the scoring result.
type Analysis struct {
	// Decision is scored, partial, unscorable, or not_model.
	Decision             string           `json:"decision"`
	Prediction           string           `json:"prediction"`
	PredictionName       string           `json:"prediction_name"`
	FamilyPrediction     string           `json:"family_prediction"`
	FamilyPredictionName string           `json:"family_prediction_name"`
	Results              []AnalysisResult `json:"results"`
	RankingScore         *float64         `json:"ranking_score"`
	Probability          *float64         `json:"probability"`
	ProbabilityStatus    string           `json:"probability_status"`
	ProbabilityScope     *string          `json:"probability_scope"`
	Calibration          *Calibration     `json:"calibration"`
	UsedOutputs          int              `json:"used_outputs"`
	Diagnostics          []Diagnostic     `json:"diagnostics"`
	Sequence             *Sequence        `json:"sequence"`
	Method               string           `json:"method"`
	ModelVersion         ModelVersion     `json:"model_version"`
	Evidence             Evidence         `json:"evidence"`
}

// LoadOptions configures Load.
type LoadOptions struct {
	// Sources are base URLs ending in "/", tried in order, or a single local directory.
	// Empty means DefaultDataURLs.
	Sources []string
	// Cache is the cache file path. Empty defaults to data/dubias/data.bin with fallback
	// to <os.TempDir()>/sub2api-dubias/data.bin.
	Cache string
	// TTL is how long after a check the cache is refreshed in the background.
	// Zero means 24 hours; a negative value checks on every load.
	TTL time.Duration
	// HTTPClient optionally overrides the HTTP client used to fetch reference data.
	HTTPClient *http.Client
}

// Detector holds a loaded reference bank and detector. It is safe for concurrent use.
type Detector struct {
	bank     *bank
	detector *detector
}

// BuiltAt returns the built_at timestamp of the loaded reference bank.
func (d *Detector) BuiltAt() string {
	if d == nil || d.bank == nil {
		return ""
	}
	return d.bank.BuiltAt
}

// KnownModels returns the model IDs present in the loaded reference bank.
func (d *Detector) KnownModels() []string {
	if d == nil || d.bank == nil {
		return nil
	}
	out := make([]string, len(d.bank.Models))
	for i, m := range d.bank.Models {
		out[i] = m.ID
	}
	return out
}

// Analyze scores one to three saved replies. Three valid replies give a calibrated
// ranking; fewer give a partial ranking unless strict is set.
func (d *Detector) Analyze(outputs []Output, strict bool) (*Analysis, error) {
	if d == nil || d.bank == nil || d.detector == nil {
		return nil, errScoringFailed
	}
	if len(outputs) < 1 || len(outputs) > 3 {
		return nil, errInvalidOutputs
	}
	prepared := make([]Output, len(outputs))
	for i, output := range outputs {
		if output.ExpectedCount <= 0 || output.ExpectedCount > maxSafeInteger {
			return nil, errInvalidOutputs
		}
		numbers := ParseNumbers(output.Text)
		text := output.Text
		if !strict && len(numbers) > output.ExpectedCount {
			text = joinNumbers(numbers[:output.ExpectedCount])
		}
		if len(numbers) < minimumNumbers(output.ExpectedCount) {
			text = ""
		}
		prepared[i] = Output{Text: text, ExpectedCount: output.ExpectedCount}
	}
	return d.score(prepared, strict)
}

// GenerateChallenges returns count random challenges (1 to 3), each asking for a
// distinct integer count from 292 to 332.
func GenerateChallenges(count int) ([]Challenge, error) {
	if count < 1 || count > 3 {
		return nil, errors.New("dubias: count must be an integer from 1 to 3")
	}
	return generateChallenges(count), nil
}

func ptr[T any](v T) *T { return &v }
