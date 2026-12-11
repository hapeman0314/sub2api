package dubias

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

//go:embed tokenizer_bank.json
var tokenizerBankJSON []byte

// TokenizerProbeItem is one probe string in the tokenizer bank.
type TokenizerProbeItem struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Text     string `json:"text"`
}

// TokenizerClass is one tokenizer lineage in the bank.
type TokenizerClass struct {
	ID           string           `json:"id"`
	Lab          string           `json:"lab"`
	LabName      string           `json:"lab_name"`
	Series       string           `json:"series"`
	SeriesZh     string           `json:"series_zh"`
	Members      []string         `json:"members"`
	Aliases      []string         `json:"aliases"`
	Counts       []int            `json:"counts"`
	Alternatives map[string][]int `json:"alternatives,omitempty"`
	Note         string           `json:"note,omitempty"`
}

// TokenizerAPIModel maps a first-party API model ID regex to its tokenizer class.
type TokenizerAPIModel struct {
	Pattern string  `json:"pattern"`
	Vendor  string  `json:"vendor"`
	Class   *string `json:"class"`
}

// TokenizerBank is the embedded or loaded tokenizer fingerprint bank (tokenizer-bank-v1).
type TokenizerBank struct {
	Schema      string `json:"schema"`
	GeneratedAt string `json:"generated_at"`
	Source      struct {
		Tool                  string `json:"tool"`
		ArchiveManifestSHA256 string `json:"archive_manifest_sha256"`
		Tokenizers            int    `json:"tokenizers"`
		Candidates            int    `json:"candidates"`
	} `json:"source"`
	Wrapper struct {
		Prefix string `json:"prefix"`
		Suffix string `json:"suffix"`
	} `json:"wrapper"`
	Probes    []TokenizerProbeItem `json:"probes"`
	Classes   []TokenizerClass     `json:"classes"`
	APIModels []TokenizerAPIModel  `json:"api_models"`

	preparedOnce sync.Once
	prepared     *preparedTokenizerBank
}

type tokenizerMatcher struct {
	re     *regexp.Regexp
	negRe  *regexp.Regexp
	restRe *regexp.Regexp
}

func compileTokenizerMatcher(pattern string) (*tokenizerMatcher, error) {
	if idx := strings.Index(pattern, "(?!"); idx >= 0 {
		// Find matching closing parenthesis for the negative lookahead group.
		depth := 0
		closeIdx := -1
		for i := idx; i < len(pattern); i++ {
			if pattern[i] == '\\' && i+1 < len(pattern) {
				i++
				continue
			}
			if pattern[i] == '(' {
				depth++
			} else if pattern[i] == ')' {
				depth--
				if depth == 0 {
					closeIdx = i
					break
				}
			}
		}
		if closeIdx < 0 {
			return nil, fmt.Errorf("unterminated negative lookahead in %q", pattern)
		}
		prefix := pattern[:idx]
		neg := pattern[idx+3 : closeIdx]
		rest := pattern[closeIdx+1:]
		re, err := regexp.Compile("(?i)" + prefix)
		if err != nil {
			return nil, err
		}
		negRe, err := regexp.Compile("(?i)^(?:" + neg + ")")
		if err != nil {
			return nil, err
		}
		var restRe *regexp.Regexp
		if rest != "" {
			restRe, err = regexp.Compile("(?i)^(?:" + rest + ")")
			if err != nil {
				return nil, err
			}
		}
		return &tokenizerMatcher{re: re, negRe: negRe, restRe: restRe}, nil
	}
	re, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return nil, err
	}
	return &tokenizerMatcher{re: re}, nil
}

func (m *tokenizerMatcher) MatchString(s string) bool {
	if m == nil || m.re == nil {
		return false
	}
	if m.negRe == nil {
		return m.re.MatchString(s)
	}
	for _, loc := range m.re.FindAllStringIndex(s, -1) {
		tail := s[loc[1]:]
		if m.negRe.MatchString(tail) {
			continue
		}
		if m.restRe != nil && !m.restRe.MatchString(tail) {
			continue
		}
		return true
	}
	return false
}

type preparedTokenizerBank struct {
	probeIndex   map[string]int
	values       [][][]int
	alienScale   []float64
	apiRegexes   []*tokenizerMatcher
	aliasRegexes [][]*tokenizerMatcher
	planMu       sync.Mutex
	plans        []tokenizerProbePlan
	initialPlans map[int][]string
}

type tokenizerProbePlan struct {
	low   int
	size  int
	roots map[string][]float64
}

var (
	defaultTokBankOnce sync.Once
	defaultTokBank     *TokenizerBank
	defaultTokBankErr  error
)

// DefaultTokenizerBank returns the embedded Dubias tokenizer bank.
func DefaultTokenizerBank() (*TokenizerBank, error) {
	defaultTokBankOnce.Do(func() {
		var b TokenizerBank
		if err := json.Unmarshal(tokenizerBankJSON, &b); err != nil {
			defaultTokBankErr = fmt.Errorf("dubias: parse embedded tokenizer_bank.json: %w", err)
			return
		}
		if err := b.Validate(); err != nil {
			defaultTokBankErr = err
			return
		}
		defaultTokBank = &b
	})
	return defaultTokBank, defaultTokBankErr
}

// Validate checks that the tokenizer bank matches tokenizer-bank-v1 and compiles all regexes.
func (b *TokenizerBank) Validate() error {
	if b == nil || b.Schema != "tokenizer-bank-v1" {
		return errors.New("dubias: tokenizer bank schema must be tokenizer-bank-v1")
	}
	if len(b.Probes) == 0 || len(b.Classes) < 2 {
		return errors.New("dubias: tokenizer bank requires probes and at least two classes")
	}
	ids := make(map[string]struct{}, len(b.Classes))
	for _, cls := range b.Classes {
		if _, dup := ids[cls.ID]; dup {
			return fmt.Errorf("dubias: duplicate tokenizer class %q", cls.ID)
		}
		ids[cls.ID] = struct{}{}
		if len(cls.Counts) != len(b.Probes) {
			return fmt.Errorf("dubias: tokenizer class %q counts length mismatch", cls.ID)
		}
		for _, alias := range cls.Aliases {
			if _, err := compileTokenizerMatcher(alias); err != nil {
				return fmt.Errorf("dubias: invalid tokenizer alias regex %q: %w", alias, err)
			}
		}
	}
	for _, m := range b.APIModels {
		if m.Class != nil {
			if _, ok := ids[*m.Class]; !ok {
				return fmt.Errorf("dubias: api model pattern %q points to unknown class %q", m.Pattern, *m.Class)
			}
		}
		if _, err := compileTokenizerMatcher(m.Pattern); err != nil {
			return fmt.Errorf("dubias: invalid api model regex %q: %w", m.Pattern, err)
		}
	}
	return nil
}

// WrapProbe wraps probe text with the bank's configured prefix and suffix.
func (b *TokenizerBank) WrapProbe(text string) string {
	return b.Wrapper.Prefix + text + b.Wrapper.Suffix
}

func (b *TokenizerBank) prepare() *preparedTokenizerBank {
	b.preparedOnce.Do(func() {
		p := &preparedTokenizerBank{
			probeIndex:   make(map[string]int, len(b.Probes)),
			values:       make([][][]int, len(b.Classes)),
			alienScale:   make([]float64, len(b.Probes)),
			apiRegexes:   make([]*tokenizerMatcher, len(b.APIModels)),
			aliasRegexes: make([][]*tokenizerMatcher, len(b.Classes)),
			initialPlans: make(map[int][]string),
		}
		for j, probe := range b.Probes {
			p.probeIndex[probe.ID] = j
		}
		for c, cls := range b.Classes {
			p.values[c] = make([][]int, len(b.Probes))
			for j, val := range cls.Counts {
				if alts, ok := cls.Alternatives[strconv.Itoa(j)]; ok && len(alts) > 0 {
					p.values[c][j] = alts
				} else {
					p.values[c][j] = []int{val}
				}
			}
			p.aliasRegexes[c] = make([]*tokenizerMatcher, len(cls.Aliases))
			for i, alias := range cls.Aliases {
				p.aliasRegexes[c][i], _ = compileTokenizerMatcher(alias)
			}
		}
		for i, m := range b.APIModels {
			p.apiRegexes[i], _ = compileTokenizerMatcher(m.Pattern)
		}
		for j := range b.Probes {
			counts := make([]int, len(b.Classes))
			for c, cls := range b.Classes {
				counts[c] = cls.Counts[j]
			}
			slices.Sort(counts)
			med := float64(counts[len(counts)/2])
			p.alienScale[j] = math.Exp(-1.0 / math.Max(1.5, tokenizerAlienSpread*med))
		}
		b.prepared = p
	})
	return b.prepared
}

// Bayesian open-set tokenizer model constants (ported from Ikaleio/dubias shared/tokenizer-posterior.ts).
const (
	tokenizerPriorKnown    = 0.8
	tokenizerPriorRelative = 0.1
	tokenizerPriorAlien    = 0.1
	tokenizerNarrow        = 0.02
	tokenizerWide          = 0.85
	tokenizerFloor         = 1e-6
	tokenizerOffsetWindow  = 3
	tokenizerAlienSpread   = 0.15
	tokenizerMinProbes     = 4
	tokenizerMaxProbes     = 20
	tokenizerStopAt        = 0.99
	tokenizerMinGain       = 1e-4
	tokenizerPlannedTop    = 24
	tokenizerPlanWindow    = 24
	tokenizerPlanRateKnown = 0.06
	tokenizerPlanRateRel   = 0.4
)

type rateWeight struct {
	rate   float64
	weight float64
}

var (
	tokenizerKnownRates = []rateWeight{
		{0.02, 0.4},
		{0.06, 0.4},
		{0.15, 0.2},
	}
	tokenizerRelativeRates = []rateWeight{
		{0.2, 0.3},
		{0.4, 0.4},
		{0.7, 0.3},
	}
	tokenizerBaselineRate = tokenizerKnownRates[0].rate
)

// TokenizerObservation is one answered probe request. ProbeID == "" denotes the baseline.
type TokenizerObservation struct {
	ProbeID       string `json:"probe"`
	Tokens        int    `json:"tokens"`
	ResponseModel string `json:"response_model,omitempty"`
}

// TokenizerClassScore holds the posterior probabilities for one tokenizer class.
type TokenizerClassScore struct {
	ID       string  `json:"id"`
	Exact    float64 `json:"exact"`
	Related  float64 `json:"related"`
	Matched  int     `json:"matched"`
	Compared int     `json:"compared"`
	Overhead int     `json:"overhead"`
}

// TokenizerLabScore aggregates posterior probability by lab.
type TokenizerLabScore struct {
	Lab     string  `json:"lab"`
	LabName string  `json:"lab_name"`
	Total   float64 `json:"total"`
}

// TokenizerPosterior summarizes the Bayesian posterior over tokenizer classes.
type TokenizerPosterior struct {
	Classes  []TokenizerClassScore `json:"classes"`
	Labs     []TokenizerLabScore   `json:"labs"`
	Unknown  float64               `json:"unknown"`
	Alien    float64               `json:"alien"`
	Answered int                   `json:"answered"`
}

// TokenizerClaimCheck checks whether the observed tokenizer is consistent with the claimed model ID.
type TokenizerClaimCheck struct {
	Expected    []string `json:"expected"`
	Vendor      string   `json:"vendor"`
	FirstParty  bool     `json:"first_party"`
	Probability float64  `json:"probability"`
	Status      string   `json:"status"` // consistent, inconsistent, uncertain
}

// TokenizerVerdict is the summarized tokenizer attribution verdict.
type TokenizerVerdict struct {
	Kind       string               `json:"kind"` // exact, related, unknown
	Top        TokenizerClassScore  `json:"top"`
	Confidence float64              `json:"confidence"`
	Claim      *TokenizerClaimCheck `json:"claim,omitempty"`
}

// TokenizerProbeResult is the complete result of an adaptive tokenizer probe run.
type TokenizerProbeResult struct {
	Observations  []TokenizerObservation `json:"observations"`
	Posterior     *TokenizerPosterior    `json:"posterior,omitempty"`
	Verdict       *TokenizerVerdict      `json:"verdict,omitempty"`
	BaselineDrift bool                   `json:"baseline_drift"`
	Error         string                 `json:"error,omitempty"`
}

// TokenizerSendFunc executes a single probe prompt and returns (inputTokens, responseModel, error).
type TokenizerSendFunc func(ctx context.Context, prompt string) (inputTokens int, responseModel string, err error)

func logSumExp(values []float64) float64 {
	if len(values) == 0 {
		return math.Inf(-1)
	}
	top := values[0]
	for _, v := range values[1:] {
		if v > top {
			top = v
		}
	}
	if math.IsInf(top, -1) {
		return top
	}
	sum := 0.0
	for _, v := range values {
		sum += math.Exp(v - top)
	}
	return top + math.Log(sum)
}

func logGeometric(distance int, p float64) float64 {
	if distance < 0 {
		distance = -distance
	}
	return math.Log((1-p)/(1+p)) + float64(distance)*math.Log(p)
}

func logResidual(distance int, rate float64) float64 {
	return logSumExp([]float64{
		math.Log(1-rate) + logGeometric(distance, tokenizerNarrow),
		math.Log(rate) + logGeometric(distance, tokenizerWide),
		math.Log(tokenizerFloor),
	})
}

func nearestResidual(delta int, allowed []int) int {
	best := math.MaxInt
	bestAbs := math.MaxInt
	for _, v := range allowed {
		diff := delta - v
		d := diff
		if d < 0 {
			d = -d
		}
		if d < bestAbs {
			bestAbs = d
			best = diff
		}
	}
	return best
}

type tokDatum struct {
	j      int // -1 for baseline
	tokens int
}

func allowedValues(p *preparedTokenizerBank, c, j int) []int {
	if j == -1 {
		return []int{0}
	}
	return p.values[c][j]
}

func classEvidence(p *preparedTokenizerBank, rows []tokDatum, c int, grid []rateWeight, baseline int) (float64, int) {
	nOffsets := 2*tokenizerOffsetWindow + 1
	prior := -math.Log(float64(nOffsets))
	terms := make([]float64, 0, nOffsets*len(grid))
	bestLog := math.Inf(-1)
	bestOffset := baseline
	residuals := make([]int, len(rows))
	for off := baseline - tokenizerOffsetWindow; off <= baseline+tokenizerOffsetWindow; off++ {
		for i, row := range rows {
			residuals[i] = nearestResidual(row.tokens-off, allowedValues(p, c, row.j))
		}
		for _, rw := range grid {
			ll := 0.0
			for i, r := range residuals {
				rate := rw.rate
				if rows[i].j == -1 {
					rate = tokenizerBaselineRate
				}
				ll += logResidual(r, rate)
			}
			terms = append(terms, prior+math.Log(rw.weight)+ll)
			if ll > bestLog {
				bestLog = ll
				bestOffset = off
			}
		}
	}
	return logSumExp(terms), bestOffset
}

func alienEvidence(p *preparedTokenizerBank, rows []tokDatum, numClasses int, baseline int) float64 {
	nOffsets := 2*tokenizerOffsetWindow + 1
	prior := -math.Log(float64(nOffsets))
	terms := make([]float64, 0, nOffsets)
	for off := baseline - tokenizerOffsetWindow; off <= baseline+tokenizerOffsetWindow; off++ {
		ll := prior
		for _, row := range rows {
			if row.j == -1 {
				ll += logResidual(row.tokens-off, tokenizerBaselineRate)
				continue
			}
			density := 0.0
			for c := range numClasses {
				d := nearestResidual(row.tokens-off, p.values[c][row.j])
				density += math.Exp(logGeometric(d, p.alienScale[row.j]))
			}
			density /= float64(numClasses)
			ll += math.Log(density + tokenizerFloor)
		}
		terms = append(terms, ll)
	}
	return logSumExp(terms)
}

// ComputeTokenizerPosterior computes the Bayesian open-set posterior over all classes in bank.
// Returns (nil, nil) if no baseline observation is present yet.
func ComputeTokenizerPosterior(bank *TokenizerBank, observations []TokenizerObservation) (*TokenizerPosterior, error) {
	if bank == nil {
		return nil, errors.New("dubias: nil tokenizer bank")
	}
	p := bank.prepare()
	rows := make([]tokDatum, 0, len(observations))
	firstBaseline := -1
	for _, obs := range observations {
		if obs.ProbeID == "" {
			rows = append(rows, tokDatum{j: -1, tokens: obs.Tokens})
			if firstBaseline < 0 {
				firstBaseline = obs.Tokens
			}
			continue
		}
		j, ok := p.probeIndex[obs.ProbeID]
		if !ok {
			return nil, fmt.Errorf("dubias: probe %q not found in tokenizer bank", obs.ProbeID)
		}
		rows = append(rows, tokDatum{j: j, tokens: obs.Tokens})
	}
	if firstBaseline < 0 {
		return nil, nil
	}
	numClasses := len(bank.Classes)
	knownLogs := make([]float64, numClasses)
	knownOffsets := make([]int, numClasses)
	relLogs := make([]float64, numClasses)
	allLogs := make([]float64, 0, 2*numClasses+1)
	for c := range numClasses {
		kl, koff := classEvidence(p, rows, c, tokenizerKnownRates, firstBaseline)
		rl, _ := classEvidence(p, rows, c, tokenizerRelativeRates, firstBaseline)
		knownLogs[c] = math.Log(tokenizerPriorKnown/float64(numClasses)) + kl
		knownOffsets[c] = koff
		relLogs[c] = math.Log(tokenizerPriorRelative/float64(numClasses)) + rl
		allLogs = append(allLogs, knownLogs[c], relLogs[c])
	}
	alienLog := math.Log(tokenizerPriorAlien) + alienEvidence(p, rows, numClasses, firstBaseline)
	allLogs = append(allLogs, alienLog)
	evidence := logSumExp(allLogs)

	var probeRows []tokDatum
	for _, row := range rows {
		if row.j != -1 {
			probeRows = append(probeRows, row)
		}
	}

	classes := make([]TokenizerClassScore, numClasses)
	labsMap := make(map[string]*TokenizerLabScore)
	unknown := math.Exp(alienLog - evidence)
	alien := unknown
	for c, cls := range bank.Classes {
		exact := math.Exp(knownLogs[c] - evidence)
		related := math.Exp(relLogs[c] - evidence)
		unknown += related
		matched := 0
		for _, row := range probeRows {
			if nearestResidual(row.tokens-knownOffsets[c], p.values[c][row.j]) == 0 {
				matched++
			}
		}
		classes[c] = TokenizerClassScore{
			ID:       cls.ID,
			Exact:    exact,
			Related:  related,
			Matched:  matched,
			Compared: len(probeRows),
			Overhead: knownOffsets[c],
		}
		lab := labsMap[cls.Lab]
		if lab == nil {
			lab = &TokenizerLabScore{Lab: cls.Lab, LabName: cls.LabName}
			labsMap[cls.Lab] = lab
		}
		lab.Total += exact + related
	}
	sort.SliceStable(classes, func(i, j int) bool {
		return classes[i].Exact+classes[i].Related > classes[j].Exact+classes[j].Related
	})
	labs := make([]TokenizerLabScore, 0, len(labsMap))
	for _, lab := range labsMap {
		labs = append(labs, *lab)
	}
	sort.SliceStable(labs, func(i, j int) bool { return labs[i].Total > labs[j].Total })
	return &TokenizerPosterior{
		Classes:  classes,
		Labs:     labs,
		Unknown:  unknown,
		Alien:    alien,
		Answered: len(probeRows),
	}, nil
}

var (
	tokDensityMu     sync.Mutex
	tokDensityTables = map[float64][]float64{}
)

func tokDensityOf(distance int, rate float64) float64 {
	if distance < 0 {
		distance = -distance
	}
	if distance > 2047 {
		distance = 2047
	}
	tokDensityMu.Lock()
	table := tokDensityTables[rate]
	if table == nil {
		table = make([]float64, 2048)
		for d := range table {
			table[d] = math.Exp(logResidual(d, rate))
		}
		tokDensityTables[rate] = table
	}
	tokDensityMu.Unlock()
	return table[distance]
}

type tokAtom struct {
	group  string
	weight float64
	kind   string // "known", "relative", "alien"
	c      int
}

func (p *preparedTokenizerBank) rootsOf(atom tokAtom, j int) []float64 {
	p.planMu.Lock()
	defer p.planMu.Unlock()
	if len(p.plans) == 0 {
		numProbes := len(p.alienScale)
		p.plans = make([]tokenizerProbePlan, numProbes)
		for pr := range numProbes {
			lo, hi := math.MaxInt, math.MinInt
			for c := range p.values {
				v := p.values[c][pr][0]
				if v < lo {
					lo = v
				}
				if v > hi {
					hi = v
				}
			}
			low := lo - tokenizerPlanWindow
			size := hi + tokenizerPlanWindow - low + 1
			p.plans[pr] = tokenizerProbePlan{
				low:   low,
				size:  size,
				roots: make(map[string][]float64),
			}
		}
	}
	plan := &p.plans[j]
	key := atom.kind + ":" + strconv.Itoa(atom.c)
	if cached, ok := plan.roots[key]; ok {
		return cached
	}
	raw := make([]float64, plan.size)
	norm := 0.0
	for i := range plan.size {
		y := plan.low + i
		var val float64
		if atom.kind != "alien" {
			rate := tokenizerPlanRateKnown
			if atom.kind == "relative" {
				rate = tokenizerPlanRateRel
			}
			val = tokDensityOf(y-p.values[atom.c][j][0], rate)
		} else {
			sum := 0.0
			for c := range p.values {
				sum += math.Exp(logGeometric(y-p.values[c][j][0], p.alienScale[j]))
			}
			val = sum
		}
		raw[i] = val
		norm += val
	}
	roots := make([]float64, plan.size)
	if norm > 0 {
		for i, v := range raw {
			roots[i] = math.Sqrt(v / norm)
		}
	}
	plan.roots[key] = roots
	return roots
}

// NextTokenizerProbes selects the next batch of probe IDs using the greedy Bhattacharyya surrogate.
func NextTokenizerProbes(bank *TokenizerBank, posterior *TokenizerPosterior, asked map[string]bool, count int) []string {
	if bank == nil || count <= 0 {
		return nil
	}
	p := bank.prepare()
	if posterior == nil && len(asked) == 0 {
		p.planMu.Lock()
		if cached, ok := p.initialPlans[count]; ok {
			out := slices.Clone(cached)
			p.planMu.Unlock()
			return out
		}
		p.planMu.Unlock()
	}
	pos := make(map[string]int, len(bank.Classes))
	for c, cls := range bank.Classes {
		pos[cls.ID] = c
	}
	var atoms []tokAtom
	if posterior != nil {
		limit := min(len(posterior.Classes), tokenizerPlannedTop)
		for _, score := range posterior.Classes[:limit] {
			c := pos[score.ID]
			atoms = append(atoms, tokAtom{group: score.ID, weight: score.Exact, kind: "known", c: c})
			if score.Related > 0 {
				atoms = append(atoms, tokAtom{group: "unknown", weight: score.Related, kind: "relative", c: c})
			}
		}
		if posterior.Alien > 0 {
			atoms = append(atoms, tokAtom{group: "unknown", weight: posterior.Alien, kind: "alien", c: -1})
		}
	} else {
		for c, cls := range bank.Classes {
			atoms = append(atoms, tokAtom{group: cls.ID, weight: 1, kind: "known", c: c})
		}
	}
	total := 0.0
	for _, a := range atoms {
		total += a.weight
	}
	if total == 0 {
		total = 1
	}
	type pair struct {
		a, b   int
		weight float64
	}
	var pairs []pair
	for a := 0; a < len(atoms); a++ {
		for b := a + 1; b < len(atoms); b++ {
			if atoms[a].group != atoms[b].group {
				pairs = append(pairs, pair{a: a, b: b, weight: math.Sqrt(atoms[a].weight*atoms[b].weight) / total})
			}
		}
	}
	type candidate struct {
		id string
		j  int
		bc []float64
	}
	candidates := make([]candidate, 0, len(bank.Probes))
	for j, probe := range bank.Probes {
		if asked[probe.ID] {
			continue
		}
		roots := make([][]float64, len(atoms))
		for i, a := range atoms {
			roots[i] = p.rootsOf(a, j)
		}
		bc := make([]float64, len(pairs))
		for t, pr := range pairs {
			bc[t] = dot(roots[pr.a], roots[pr.b])
		}
		candidates = append(candidates, candidate{id: probe.ID, j: j, bc: bc})
	}
	remaining := make([]float64, len(pairs))
	for i := range remaining {
		remaining[i] = 1
	}
	chosen := make([]string, 0, count)
	chosenSet := make(map[string]bool, count)
	for len(chosen) < count {
		bestIdx := -1
		bestGain := -1.0
		for i, cand := range candidates {
			if chosenSet[cand.id] {
				continue
			}
			gain := 0.0
			for t, pr := range pairs {
				gain += pr.weight * remaining[t] * (1 - cand.bc[t])
			}
			if gain > bestGain {
				bestGain = gain
				bestIdx = i
			}
		}
		if bestIdx < 0 || bestGain < tokenizerMinGain {
			break
		}
		best := candidates[bestIdx]
		chosen = append(chosen, best.id)
		chosenSet[best.id] = true
		for t, v := range best.bc {
			remaining[t] *= v
		}
	}
	if posterior == nil && len(asked) == 0 {
		p.planMu.Lock()
		p.initialPlans[count] = slices.Clone(chosen)
		p.planMu.Unlock()
	}
	return chosen
}

// TokenizerProbingDone reports whether enough evidence has accumulated or budget is exhausted.
func TokenizerProbingDone(posterior *TokenizerPosterior, maxProbes int) bool {
	if posterior == nil {
		return false
	}
	if maxProbes <= 0 {
		maxProbes = tokenizerMaxProbes
	}
	if posterior.Answered >= maxProbes {
		return true
	}
	if posterior.Answered < tokenizerMinProbes {
		return false
	}
	if len(posterior.Classes) == 0 {
		return true
	}
	return math.Max(posterior.Classes[0].Exact, posterior.Unknown) >= tokenizerStopAt
}

func normalizeTokenizerModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndex(id, "/"); slash >= 0 {
		id = id[slash+1:]
	}
	if colon := strings.Index(id, ":"); colon >= 0 {
		id = id[:colon]
	}
	return id
}

// ExpectedTokenizerClasses maps a claimed model ID to expected tokenizer class IDs.
func ExpectedTokenizerClasses(bank *TokenizerBank, model string) (expected []string, vendor string, firstParty bool, matched bool) {
	if bank == nil {
		return nil, "", false, false
	}
	id := normalizeTokenizerModelID(model)
	if id == "" {
		return nil, "", false, false
	}
	p := bank.prepare()
	for i, m := range bank.APIModels {
		if p.apiRegexes[i].MatchString(id) {
			if m.Class != nil && *m.Class != "" {
				return []string{*m.Class}, m.Vendor, true, true
			}
			return []string{}, m.Vendor, true, true
		}
	}
	var classes []string
	var labName string
	for c, cls := range bank.Classes {
		for _, re := range p.aliasRegexes[c] {
			if re.MatchString(id) {
				classes = append(classes, cls.ID)
				if labName == "" {
					labName = cls.LabName
				}
				break
			}
		}
	}
	if len(classes) == 0 {
		return nil, "", false, false
	}
	return classes, labName, false, true
}

// EvaluateTokenizerVerdict summarizes the tokenizer posterior and checks it against model.
func EvaluateTokenizerVerdict(bank *TokenizerBank, posterior *TokenizerPosterior, model string) *TokenizerVerdict {
	if bank == nil || posterior == nil || len(posterior.Classes) == 0 {
		return nil
	}
	byExact := posterior.Classes[0]
	byRelated := posterior.Classes[0]
	for _, s := range posterior.Classes[1:] {
		if s.Exact > byExact.Exact {
			byExact = s
		}
		if s.Related > byRelated.Related {
			byRelated = s
		}
	}
	var kind string
	var top TokenizerClassScore
	var confidence float64
	switch {
	case byExact.Exact >= posterior.Unknown:
		kind, top, confidence = "exact", byExact, byExact.Exact
	case byRelated.Related >= posterior.Alien:
		kind, top, confidence = "related", byRelated, byRelated.Related
	default:
		kind, top, confidence = "unknown", posterior.Classes[0], posterior.Unknown
	}
	var claim *TokenizerClaimCheck
	if expected, vendor, firstParty, ok := ExpectedTokenizerClasses(bank, model); ok {
		prob := posterior.Unknown
		if len(expected) > 0 {
			prob = 0
			includeRelatives := !firstParty
			for _, s := range posterior.Classes {
				if slices.Contains(expected, s.ID) {
					prob += s.Exact
					if includeRelatives {
						prob += s.Related
					}
				}
			}
		}
		status := "uncertain"
		switch {
		case prob >= 0.9:
			status = "consistent"
		case prob <= 0.1:
			status = "inconsistent"
		}
		claim = &TokenizerClaimCheck{
			Expected:    expected,
			Vendor:      vendor,
			FirstParty:  firstParty,
			Probability: prob,
			Status:      status,
		}
	}
	return &TokenizerVerdict{
		Kind:       kind,
		Top:        top,
		Confidence: confidence,
		Claim:      claim,
	}
}

// RunTokenizerProbe executes an adaptive tokenizer probe round using sendFn.
// It sends the initial baseline + adaptive batches until convergence or maxProbes,
// then repeats the baseline once to check for hidden-input drift.
func RunTokenizerProbe(
	ctx context.Context,
	bank *TokenizerBank,
	claimedModel string,
	concurrency int,
	maxProbes int,
	sendFn TokenizerSendFunc,
) *TokenizerProbeResult {
	res := &TokenizerProbeResult{}
	if bank == nil {
		res.Error = "tokenizer bank is nil"
		return res
	}
	if sendFn == nil {
		res.Error = "tokenizer probe transport is nil"
		return res
	}
	if concurrency < 1 {
		concurrency = 4
	}
	if maxProbes <= 0 {
		maxProbes = tokenizerMaxProbes
	}
	probeText := make(map[string]string, len(bank.Probes))
	for _, pr := range bank.Probes {
		probeText[pr.ID] = pr.Text
	}
	asked := make(map[string]bool)
	var mu sync.Mutex

	runBatch := func(ids []string) bool {
		var wg sync.WaitGroup
		sem := make(chan struct{}, concurrency)
		for _, id := range ids {
			if id != "" {
				asked[id] = true
			}
			wg.Add(1)
			go func(probeID string) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					mu.Lock()
					if res.Error == "" {
						res.Error = ctx.Err().Error()
					}
					mu.Unlock()
					return
				}
				mu.Lock()
				hasErr := res.Error != ""
				mu.Unlock()
				if hasErr {
					return
				}
				rawText := ""
				if probeID != "" {
					rawText = probeText[probeID]
				}
				tokens, respModel, err := sendFn(ctx, bank.WrapProbe(rawText))
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					if res.Error == "" {
						res.Error = err.Error()
					}
					return
				}
				res.Observations = append(res.Observations, TokenizerObservation{
					ProbeID:       probeID,
					Tokens:        tokens,
					ResponseModel: respModel,
				})
				if post, postErr := ComputeTokenizerPosterior(bank, res.Observations); postErr == nil {
					res.Posterior = post
				}
			}(id)
		}
		wg.Wait()
		return res.Error == ""
	}

	firstBatch := append([]string{""}, NextTokenizerProbes(bank, nil, asked, min(concurrency-1, maxProbes))...)
	if len(firstBatch) == 1 && maxProbes > 0 {
		firstBatch = append(firstBatch, NextTokenizerProbes(bank, nil, asked, 1)...)
	}
	if runBatch(firstBatch) {
		for res.Posterior != nil && !TokenizerProbingDone(res.Posterior, maxProbes) {
			remaining := maxProbes - res.Posterior.Answered
			if remaining <= 0 {
				break
			}
			next := NextTokenizerProbes(bank, res.Posterior, asked, min(concurrency, remaining))
			if len(next) == 0 || !runBatch(next) {
				break
			}
		}
		if res.Error == "" && runBatch([]string{""}) {
			var firstBase int
			seenBase := false
			for _, obs := range res.Observations {
				if obs.ProbeID != "" {
					continue
				}
				if !seenBase {
					firstBase = obs.Tokens
					seenBase = true
				} else if obs.Tokens != firstBase {
					res.BaselineDrift = true
				}
			}
		}
	}
	if res.Posterior != nil && res.Posterior.Answered > 0 {
		res.Verdict = EvaluateTokenizerVerdict(bank, res.Posterior, claimedModel)
	}
	return res
}
