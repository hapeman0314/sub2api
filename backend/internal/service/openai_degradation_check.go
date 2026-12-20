package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
)

const (
	// AccountTestModeDegradationCandy runs the deterministic candy pigeonhole
	// reasoning probe plus upstream response.model attribution verification.
	AccountTestModeDegradationCandy = "degradation_candy"
	// AccountTestModeDegradationRandom runs a freshly generated deterministic
	// grid-path or weighted-XOR reasoning probe plus response.model attribution.
	AccountTestModeDegradationRandom = "degradation_random"

	// AccountExtraDegradationStatus stores the latest lightweight degradation
	// check snapshot inside accounts.extra (zero SQL migration).
	AccountExtraDegradationStatus = "degradation_status"

	// SettingKeyScheduledTestPlanConfigs persists optional per-plan degradation
	// metadata in the settings table (zero SQL migration).
	SettingKeyScheduledTestPlanConfigs = "scheduled_test_plan_degradation_configs"

	DegradationVerdictNormal   = "normal"
	DegradationVerdictDegraded = "degraded"

	DegradationReasonOK                     = "ok"
	DegradationReasonModelDowngrade         = "model_downgrade"
	DegradationReasonAnswerMismatch         = "answer_mismatch"
	DegradationReasonModelAndAnswerDegraded = "model_downgrade_and_answer_mismatch"
	defaultScheduledDegradationThreshold    = 2
	maxScheduledDegradationThreshold        = 5

	accountTestDegradationResultKey     = "account_test_degradation_result"
	accountTestDegradationPrevPausedKey = "account_test_degradation_prev_paused"
)

type openAIDegradationCheckSpec struct {
	mode     string
	family   string
	prompt   string
	evaluate func(output string) bool
}

func prepareOpenAIDegradationCheckSpec(mode string) (*openAIDegradationCheckSpec, error) {
	switch normalizeAccountTestMode(mode) {
	case AccountTestModeDegradationCandy:
		return &openAIDegradationCheckSpec{
			mode:     AccountTestModeDegradationCandy,
			family:   "candy",
			prompt:   CandyDegradationPrompt,
			evaluate: CandyAnswerCorrect,
		}, nil
	case AccountTestModeDegradationRandom:
		q, err := GenerateRandomDegradationQuestion(nil)
		if err != nil {
			return nil, err
		}
		return &openAIDegradationCheckSpec{
			mode:   AccountTestModeDegradationRandom,
			family: q.Family,
			prompt: q.Prompt,
			evaluate: func(output string) bool {
				return EvaluateRandomDegradationAnswer(output, q.Family, q.ReferenceJSON)
			},
		}, nil
	default:
		return nil, nil
	}
}

// CandyDegradationPrompt is the classic deterministic pigeonhole reasoning
// problem whose unique exact answer is 21.
const CandyDegradationPrompt = `在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果才能保证手中同时拥有不同形状的苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味匹配五角星苹果味糖果都满足要求）
苹果味 桃子味 西瓜味
圆形 7 9 8
五角星形 7 6 4

请直接输出最终整数答案，不要附带解题过程或多余文字。`

// AccountDegradationSnapshot records the latest lightweight anti-degradation
// check outcome inside accounts.extra["degradation_status"].
type AccountDegradationSnapshot struct {
	Verdict             string `json:"verdict"`
	Reason              string `json:"reason,omitempty"`
	Mode                string `json:"mode"`
	RequestedModel      string `json:"requested_model"`
	ObservedModel       string `json:"observed_model,omitempty"`
	QuestionFamily      string `json:"question_family,omitempty"`
	AnswerCorrect       bool   `json:"answer_correct"`
	ModelDowngraded     bool   `json:"model_downgraded"`
	ConsecutiveDegraded int    `json:"consecutive_degraded"`
	CheckedAt           string `json:"checked_at"`
	AutoPaused          bool   `json:"auto_paused,omitempty"`
}

// ScheduledTestPlanDegradationConfig holds optional per-plan anti-degradation
// settings persisted as JSON in the settings table.
type ScheduledTestPlanDegradationConfig struct {
	TestMode            string `json:"test_mode,omitempty"`
	DegradedThreshold   int    `json:"degraded_threshold,omitempty"`
	AutoPauseOnDegraded bool   `json:"auto_pause_on_degraded,omitempty"`
}

// IsDegradationTestMode reports whether mode is one of the anti-degradation
// check modes.
func IsDegradationTestMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case AccountTestModeDegradationCandy, AccountTestModeDegradationRandom:
		return true
	default:
		return false
	}
}

func normalizeScheduledTestMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case AccountTestModeDegradationCandy:
		return AccountTestModeDegradationCandy
	case AccountTestModeDegradationRandom:
		return AccountTestModeDegradationRandom
	default:
		return AccountTestModeDefault
	}
}

func normalizeDegradedThreshold(threshold int) int {
	if threshold <= 0 {
		return defaultScheduledDegradationThreshold
	}
	if threshold > maxScheduledDegradationThreshold {
		return maxScheduledDegradationThreshold
	}
	return threshold
}

// Match a final answer, not a substring of a different number or a discussion
// of possible answers. Formatting, common answer prefixes and candy units are
// allowed; contradictions, multiple answers and decimal numbers are not.
var candyAnswerPattern = regexp.MustCompile(`^(?:(?:最终)?(?:答案|结果)(?:为|是)?[:：]?|(?:最少|至少)(?:需要)?(?:取出|抽取|摸出)?|(?:需要|取出|抽取|摸出))?(?:21|二十一)(?:个|颗|粒)?(?:糖果|糖)?(?:即可)?[。.!！]?$|^(?:(?:the)?answer(?:is|:)?|atleast)?21(?:candies)?[.!]?$`)
var candySplitNumberPattern = regexp.MustCompile(`[0-9０-９][\s\p{Zs}*_]+[0-9０-９]`)

// CandyAnswerCorrect checks whether an LLM output strictly gives the exact
// candy problem answer (21).
func CandyAnswerCorrect(output string) bool {
	if candySplitNumberPattern.MatchString(output) {
		return false
	}
	normalized := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || strings.ContainsRune("*_`\"'“”", r) {
			return -1
		}
		if r >= '０' && r <= '９' {
			return '0' + r - '０'
		}
		return unicode.ToLower(r)
	}, output)
	return candyAnswerPattern.MatchString(normalized)
}

// RandomDegradationQuestion represents a freshly generated, deterministically
// verifiable reasoning question.
type RandomDegradationQuestion struct {
	ID            string
	Family        string // "paths" | "weighted_xor"
	Prompt        string
	ReferenceJSON string
}

type degradationGridPoint struct{ X, Y int }

type degradationPathProblem struct {
	Width, Height, Turns int
	Blocked              [3]degradationGridPoint
	Checkpoints          [2]degradationGridPoint
}

type degradationPathAnswer struct {
	Count int    `json:"count"`
	First string `json:"first"`
}

type degradationPathState struct{ X, Y, Last, Turns, Hits, Run int }

func solveDegradationPath(p degradationPathProblem) degradationPathAnswer {
	memo := make(map[degradationPathState]int)
	blocked := func(x, y int) bool {
		for _, point := range p.Blocked {
			if point.X == x && point.Y == y {
				return true
			}
		}
		return false
	}
	next := func(state degradationPathState, direction int) degradationPathState {
		if direction == 1 {
			state.X++
			state.Run++
		} else {
			state.Y++
			state.Run = 0
		}
		if state.Last != 0 && state.Last != direction {
			state.Turns++
		}
		state.Last = direction
		for _, point := range p.Checkpoints {
			if point.X == state.X && point.Y == state.Y {
				state.Hits++
			}
		}
		return state
	}
	var count func(degradationPathState) int
	count = func(state degradationPathState) int {
		if state.X > p.Width || state.Y > p.Height || state.Turns > p.Turns || state.Hits > 1 || state.Run >= 3 || blocked(state.X, state.Y) {
			return 0
		}
		if state.X == p.Width && state.Y == p.Height {
			if state.Turns == p.Turns && state.Hits == 1 {
				return 1
			}
			return 0
		}
		if value, ok := memo[state]; ok {
			return value
		}
		value := count(next(state, 1)) + count(next(state, 2))
		memo[state] = value
		return value
	}
	state := degradationPathState{}
	answer := degradationPathAnswer{Count: count(state)}
	if answer.Count == 0 {
		return answer
	}
	var first strings.Builder
	for state.X != p.Width || state.Y != p.Height {
		if right := next(state, 1); count(right) > 0 {
			_ = first.WriteByte('R')
			state = right
		} else {
			_ = first.WriteByte('U')
			state = next(state, 2)
		}
	}
	answer.First = first.String()
	return answer
}

func generateDegradationPathQuestion(rng *mathrand.Rand) (string, any, error) {
	for range 128 {
		p := degradationPathProblem{Width: 5 + rng.IntN(3), Height: 5 + rng.IntN(3), Turns: 4 + rng.IntN(4)}
		var points []degradationGridPoint
		for x := 0; x <= p.Width; x++ {
			for y := 0; y <= p.Height; y++ {
				if (x != 0 || y != 0) && (x != p.Width || y != p.Height) {
					points = append(points, degradationGridPoint{x, y})
				}
			}
		}
		order := rng.Perm(len(points))
		for i := range p.Blocked {
			p.Blocked[i] = points[order[i]]
		}
		for i := range p.Checkpoints {
			p.Checkpoints[i] = points[order[i+3]]
		}
		answer := solveDegradationPath(p)
		if answer.Count < 3 {
			continue
		}
		pointText := func(point degradationGridPoint) string { return fmt.Sprintf("(%d,%d)", point.X, point.Y) }
		prompt := fmt.Sprintf(
			"从格点(0,0)走到(%d,%d)，每步只能R=(1,0)或U=(0,1)。不能经过禁点%s、%s、%s；检查点%s、%s必须恰好经过一个。相邻动作字母不同时算一次转向，第一步不算，必须恰好转向%d次。动作串不得包含连续三个R。求合法动作串总数及字典序最小的动作串，规定R<U。只输出JSON对象，字段count为整数，first为动作串，不加解释或代码块。",
			p.Width, p.Height,
			pointText(p.Blocked[0]), pointText(p.Blocked[1]), pointText(p.Blocked[2]),
			pointText(p.Checkpoints[0]), pointText(p.Checkpoints[1]),
			p.Turns,
		)
		return prompt, answer, nil
	}
	return "", nil, fmt.Errorf("random path question unavailable")
}

type degradationXORObservation struct {
	Indices []int
	Value   int
	Weight  int
}

type degradationXORAnswer struct {
	Penalty     int      `json:"penalty"`
	Assignments []string `json:"assignments"`
}

func solveDegradationXOR(rows []degradationXORObservation) degradationXORAnswer {
	answer := degradationXORAnswer{Penalty: int(^uint(0) >> 1)}
	for assignment := range 64 {
		bits := make([]byte, 6)
		for i := range bits {
			bits[i] = '0' + byte(assignment>>(5-i)&1)
		}
		penalty := 0
		for _, row := range rows {
			value := 0
			for _, index := range row.Indices {
				value ^= int(bits[index] - '0')
			}
			if value != row.Value {
				penalty += row.Weight
			}
		}
		if penalty < answer.Penalty {
			answer.Penalty = penalty
			answer.Assignments = nil
		}
		if penalty == answer.Penalty {
			answer.Assignments = append(answer.Assignments, string(bits))
		}
	}
	return answer
}

func generateDegradationXORQuestion(rng *mathrand.Rand) (string, any, error) {
	indices := [][]int{{0, 1}, {1, 2}, {2, 3}, {3, 4}, {4, 5}, {0, 5}, {0, 2, 4}, {1, 3, 5}, {0, 3, 4}, {1, 2, 5}, {0, 1, 5}}
	for range 128 {
		truth := rng.IntN(64)
		order := rng.Perm(len(indices))
		corrupt := map[int]bool{order[0]: true, order[1]: true, order[2]: true}
		rows := make([]degradationXORObservation, len(indices))
		for i, members := range indices {
			value := 0
			for _, index := range members {
				value ^= truth >> index & 1
			}
			if corrupt[i] {
				value ^= 1
			}
			rows[i] = degradationXORObservation{Indices: members, Value: value, Weight: 1 + rng.IntN(6)}
		}
		answer := solveDegradationXOR(rows)
		if answer.Penalty == 0 || len(answer.Assignments) > 4 {
			continue
		}
		var prompt strings.Builder
		_, _ = prompt.WriteString("寄存器A,B,C,D,E,F各取0或1。以下观测可能有误，XOR为异或，即各位之和模2。总代价为所有不成立观测的违背代价之和；不限制错误条数，不是让错误条数最少。\n")
		for i, row := range rows {
			members := make([]string, len(row.Indices))
			for j, index := range row.Indices {
				members[j] = string(rune('A' + index))
			}
			fmt.Fprintf(&prompt, "%d. %s = %d；违背代价%d\n", i+1, strings.Join(members, " XOR "), row.Value, row.Weight)
		}
		_, _ = prompt.WriteString("求最小总代价及所有最优赋值。只输出JSON对象，字段penalty为整数，assignments为六位01字符串数组，从左至右对应ABCDEF，按字典序升序。不加解释或代码块。")
		return prompt.String(), answer, nil
	}
	return "", nil, fmt.Errorf("random XOR question unavailable")
}

// GenerateRandomDegradationQuestion creates one fresh deterministic reasoning
// question (either "paths" or "weighted_xor") from the provided entropy source.
func GenerateRandomDegradationQuestion(source io.Reader) (*RandomDegradationQuestion, error) {
	if source == nil {
		source = rand.Reader
	}
	var seed [16]byte
	if _, err := io.ReadFull(source, seed[:]); err != nil {
		return nil, fmt.Errorf("random question entropy unavailable: %w", err)
	}
	// Non-cryptographic expansion of a fresh crypto/rand seed for deterministic test generation.
	rng := mathrand.New(mathrand.NewPCG(binary.LittleEndian.Uint64(seed[:8]), binary.LittleEndian.Uint64(seed[8:]))) //nolint:gosec
	var (
		family string
		prompt string
		answer any
		err    error
	)
	if rng.IntN(2) == 0 {
		family = "paths"
		prompt, answer, err = generateDegradationPathQuestion(rng)
	} else {
		family = "weighted_xor"
		prompt, answer, err = generateDegradationXORQuestion(rng)
	}
	if err != nil {
		return nil, err
	}
	ref, err := json.Marshal(answer)
	if err != nil {
		return nil, fmt.Errorf("marshal reference answer: %w", err)
	}
	digest := sha256.Sum256([]byte(prompt))
	return &RandomDegradationQuestion{
		ID:            fmt.Sprintf("%x", digest[:16]),
		Family:        family,
		Prompt:        prompt,
		ReferenceJSON: string(ref),
	}, nil
}

func extractJSONObjectText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "```") {
		if idx := strings.Index(trimmed, "\n"); idx >= 0 {
			trimmed = trimmed[idx+1:]
		}
		if end := strings.LastIndex(trimmed, "```"); end >= 0 {
			trimmed = trimmed[:end]
		}
		trimmed = strings.TrimSpace(trimmed)
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		return trimmed[start : end+1]
	}
	return trimmed
}

// EvaluateRandomDegradationAnswer checks whether the model output matches the
// exact reference JSON for a generated random reasoning question.
func EvaluateRandomDegradationAnswer(output, family, referenceJSON string) bool {
	payload := extractJSONObjectText(output)
	if payload == "" || !json.Valid([]byte(payload)) {
		return false
	}
	switch family {
	case "paths":
		var want, got degradationPathAnswer
		if json.Unmarshal([]byte(referenceJSON), &want) != nil || json.Unmarshal([]byte(payload), &got) != nil {
			return false
		}
		return got.Count == want.Count && strings.EqualFold(strings.TrimSpace(got.First), strings.TrimSpace(want.First))
	case "weighted_xor":
		var want, got degradationXORAnswer
		if json.Unmarshal([]byte(referenceJSON), &want) != nil || json.Unmarshal([]byte(payload), &got) != nil {
			return false
		}
		if got.Penalty != want.Penalty || len(got.Assignments) != len(want.Assignments) {
			return false
		}
		gotSorted := append([]string(nil), got.Assignments...)
		wantSorted := append([]string(nil), want.Assignments...)
		slices.Sort(gotSorted)
		slices.Sort(wantSorted)
		return slices.Equal(gotSorted, wantSorted)
	default:
		return false
	}
}

var openAIModelDateSuffixRe = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`)

func normalizeOpenAIModelForAttribution(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	m = openAIModelDateSuffixRe.ReplaceAllString(m, "")
	m = strings.TrimSuffix(m, "-latest")
	return m
}

func hasOpenAISmallerTierSuffix(model string) bool {
	for _, suffix := range []string{"-mini", "-nano", "-lite", "-flash", "-spark"} {
		if strings.Contains(model, suffix) {
			return true
		}
	}
	return false
}

// IsOpenAIModelDowngraded reports whether the upstream-echoed response.model
// indicates a silent model downgrade relative to the requested upstream model
// (e.g. requesting gpt-6.3-astra and receiving 5.6-luna / gpt-5.6-luna, or
// requesting a full model and receiving a -mini/-nano tier).
func IsOpenAIModelDowngraded(requestedModel, observedModel string) bool {
	req := normalizeOpenAIModelForAttribution(requestedModel)
	obs := normalizeOpenAIModelForAttribution(observedModel)
	if req == "" || obs == "" {
		return false
	}
	if req == obs {
		return false
	}
	// Strip optional leading "gpt-" for comparison against bare codenames like "5.6-luna".
	reqBare := strings.TrimPrefix(req, "gpt-")
	obsBare := strings.TrimPrefix(obs, "gpt-")
	if reqBare == obsBare {
		return false
	}
	// If observed is a snapshot/variant of the exact requested model (e.g.
	// gpt-5.4 -> gpt-5.4-chat or gpt-5.4-20260401), allow it unless it adds a
	// smaller tier suffix (-mini/-nano/-lite/-flash/-spark) that was not requested.
	if strings.HasPrefix(obsBare, reqBare+"-") {
		return !hasOpenAISmallerTierSuffix(reqBare) && hasOpenAISmallerTierSuffix(obsBare)
	}
	// Otherwise the upstream returned a materially different model family/codename
	// (e.g. gpt-6.3-astra -> gpt-5.6-luna / 5.6-luna).
	return true
}

// ReadAccountDegradationSnapshot decodes account.Extra["degradation_status"].
func ReadAccountDegradationSnapshot(account *Account) *AccountDegradationSnapshot {
	if account == nil || account.Extra == nil {
		return nil
	}
	raw, ok := account.Extra[AccountExtraDegradationStatus]
	if !ok || raw == nil {
		return nil
	}
	if snap, ok := raw.(*AccountDegradationSnapshot); ok && snap != nil {
		copied := *snap
		return &copied
	}
	if snap, ok := raw.(AccountDegradationSnapshot); ok {
		return &snap
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var snap AccountDegradationSnapshot
	if json.Unmarshal(data, &snap) != nil || snap.Verdict == "" {
		return nil
	}
	return &snap
}

func buildAccountDegradationSnapshot(
	prev *AccountDegradationSnapshot,
	mode string,
	requestedModel string,
	observedModel string,
	questionFamily string,
	answerCorrect bool,
	now time.Time,
) *AccountDegradationSnapshot {
	modelDowngraded := IsOpenAIModelDowngraded(requestedModel, observedModel)
	degraded := modelDowngraded || !answerCorrect
	snap := &AccountDegradationSnapshot{
		Verdict:         DegradationVerdictNormal,
		Reason:          DegradationReasonOK,
		Mode:            mode,
		RequestedModel:  requestedModel,
		ObservedModel:   observedModel,
		QuestionFamily:  questionFamily,
		AnswerCorrect:   answerCorrect,
		ModelDowngraded: modelDowngraded,
		CheckedAt:       now.UTC().Format(time.RFC3339),
	}
	if degraded {
		snap.Verdict = DegradationVerdictDegraded
		switch {
		case modelDowngraded && !answerCorrect:
			snap.Reason = DegradationReasonModelAndAnswerDegraded
		case modelDowngraded:
			snap.Reason = DegradationReasonModelDowngrade
		default:
			snap.Reason = DegradationReasonAnswerMismatch
		}
		if prev != nil && prev.Verdict == DegradationVerdictDegraded {
			snap.ConsecutiveDegraded = prev.ConsecutiveDegraded + 1
			snap.AutoPaused = prev.AutoPaused
		} else {
			snap.ConsecutiveDegraded = 1
		}
	}
	return snap
}

func formatDegradationFailureMessage(snap *AccountDegradationSnapshot) string {
	if snap == nil {
		return "degraded"
	}
	parts := []string{fmt.Sprintf("degraded(%s)", snap.Reason)}
	if snap.ObservedModel != "" && snap.ModelDowngraded {
		parts = append(parts, fmt.Sprintf("requested=%s observed=%s", snap.RequestedModel, snap.ObservedModel))
	} else if snap.ObservedModel != "" {
		parts = append(parts, fmt.Sprintf("model=%s", snap.ObservedModel))
	}
	if !snap.AnswerCorrect {
		if snap.Mode == AccountTestModeDegradationCandy {
			parts = append(parts, "candy_answer!=21")
		} else if snap.QuestionFamily != "" {
			parts = append(parts, fmt.Sprintf("random_%s_mismatch", snap.QuestionFamily))
		} else {
			parts = append(parts, "answer_mismatch")
		}
	}
	if snap.ConsecutiveDegraded > 0 {
		parts = append(parts, fmt.Sprintf("streak=%d", snap.ConsecutiveDegraded))
	}
	return strings.Join(parts, " | ")
}

func formatDegradationStatusLine(snap *AccountDegradationSnapshot) string {
	if snap == nil {
		return ""
	}
	modelPart := snap.RequestedModel
	if snap.ObservedModel != "" {
		if snap.ModelDowngraded {
			modelPart = fmt.Sprintf("%s -> %s (downgraded)", snap.RequestedModel, snap.ObservedModel)
		} else {
			modelPart = snap.ObservedModel
		}
	}
	answerPart := "OK"
	if !snap.AnswerCorrect {
		answerPart = "MISMATCH"
	}
	if snap.Verdict == DegradationVerdictDegraded {
		return fmt.Sprintf("[DEGRADED:%s] model=%s | answer=%s | streak=%d", snap.Reason, modelPart, answerPart, snap.ConsecutiveDegraded)
	}
	return fmt.Sprintf("[NORMAL] model=%s | answer=%s", modelPart, answerPart)
}

func persistAccountDegradationSnapshot(ctx context.Context, accountRepo AccountRepository, account *Account, snap *AccountDegradationSnapshot) error {
	if accountRepo == nil || account == nil || snap == nil {
		return nil
	}
	updates := map[string]any{
		AccountExtraDegradationStatus: snap,
	}
	if err := accountRepo.UpdateExtra(ctx, account.ID, updates); err != nil {
		return err
	}
	mergeAccountExtra(account, updates)
	return nil
}

func (s *AccountTestService) finalizeOpenAIDegradationCheck(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	requestedModel string,
	observedModel string,
	responseText string,
	spec *openAIDegradationCheckSpec,
) error {
	prev := ReadAccountDegradationSnapshot(account)
	prevAutoPaused := prev != nil && prev.AutoPaused
	answerCorrect := spec != nil && spec.evaluate != nil && spec.evaluate(responseText)
	mode := AccountTestModeDegradationCandy
	family := ""
	if spec != nil {
		mode = spec.mode
		family = spec.family
	}
	snap := buildAccountDegradationSnapshot(prev, mode, requestedModel, observedModel, family, answerCorrect, time.Now())
	if err := persistAccountDegradationSnapshot(ctx, s.accountRepo, account, snap); err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to persist degradation status: %s", err.Error()))
	}
	if c != nil {
		c.Set(accountTestDegradationResultKey, snap)
		c.Set(accountTestDegradationPrevPausedKey, prevAutoPaused)
	}
	s.sendEvent(c, TestEvent{
		Type:  "status",
		Text:  formatDegradationStatusLine(snap),
		Code:  snap.Verdict,
		Model: snap.ObservedModel,
		Data:  snap,
	})
	if snap.Verdict == DegradationVerdictDegraded {
		errMsg := formatDegradationFailureMessage(snap)
		s.sendEvent(c, TestEvent{
			Type:    "test_complete",
			Success: false,
			Model:   snap.ObservedModel,
			Error:   errMsg,
			Data:    snap,
		})
		return fmt.Errorf("%s", errMsg)
	}
	s.sendEvent(c, TestEvent{
		Type:    "test_complete",
		Success: true,
		Model:   snap.ObservedModel,
		Data:    snap,
	})
	return nil
}
