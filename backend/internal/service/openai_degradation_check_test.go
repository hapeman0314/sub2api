package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

func TestCandyAnswerCorrect(t *testing.T) {
	for _, valid := range []string{
		"21",
		"21个",
		"21 颗糖果。",
		"答案是 21 个糖果。",
		"最终答案: **21**",
		"至少需要21个",
		"最少需要取出21个糖果。",
		"二十一颗糖果",
		"２１个",
		"The answer is 21.",
		"21 candies",
	} {
		require.True(t, CandyAnswerCorrect(valid), "expected valid: %q", valid)
	}
	for _, invalid := range []string{
		"",
		"20",
		"22",
		"21.5",
		"2 1",
		"20 or 21",
		"最少20或21个",
		"大约21个吧，也许22个",
		"121",
	} {
		require.False(t, CandyAnswerCorrect(invalid), "expected invalid: %q", invalid)
	}
}

func TestRandomDegradationQuestionRoundTrip(t *testing.T) {
	seenFamilies := map[string]bool{}
	for i := byte(1); i <= 20; i++ {
		seed := bytes.Repeat([]byte{i, i + 7, i + 13, i + 29}, 4)
		q, err := GenerateRandomDegradationQuestion(bytes.NewReader(seed))
		require.NoError(t, err)
		require.NotEmpty(t, q.ID)
		require.NotEmpty(t, q.Prompt)
		require.NotEmpty(t, q.ReferenceJSON)
		seenFamilies[q.Family] = true

		require.True(t, EvaluateRandomDegradationAnswer(q.ReferenceJSON, q.Family, q.ReferenceJSON))
		require.True(t, EvaluateRandomDegradationAnswer("```json\n"+q.ReferenceJSON+"\n```", q.Family, q.ReferenceJSON))
		require.False(t, EvaluateRandomDegradationAnswer(`{"count":999,"first":"UUUU"}`, q.Family, q.ReferenceJSON))
		require.False(t, EvaluateRandomDegradationAnswer(`not json`, q.Family, q.ReferenceJSON))
	}
	require.True(t, seenFamilies["paths"], "expected paths family generated")
	require.True(t, seenFamilies["weighted_xor"], "expected weighted_xor family generated")
}

func TestIsOpenAIModelDowngraded(t *testing.T) {
	cases := []struct {
		req  string
		obs  string
		want bool
	}{
		{"gpt-6.3-astra", "gpt-6.3-astra", false},
		{"gpt-6.3-astra", "gpt-6.3-astra-2026-12-01", false},
		{"gpt-6.3-astra", "6.3-astra", false},
		{"gpt-6.3-astra", "gpt-5.6-luna", true},
		{"gpt-6.3-astra", "5.6-luna", true},
		{"gpt-6.3-astra", "gpt-5.4", true},
		{"gpt-5.4", "gpt-5.4-mini", true},
		{"gpt-5.4", "gpt-5.4-nano", true},
		{"gpt-5.4-mini", "gpt-5.4-mini-2026-04-01", false},
		{"gpt-5.4", "", false},
		{"", "gpt-5.6-luna", false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, IsOpenAIModelDowngraded(tc.req, tc.obs), "req=%q obs=%q", tc.req, tc.obs)
	}
}

type degradationTestUpstream struct {
	observedModel string
	answerText    string
	lastBody      string
}

func (u *degradationTestUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	b, _ := io.ReadAll(req.Body)
	u.lastBody = string(b)
	sse := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_deg","model":"` + u.observedModel + `"}}`,
		`data: {"type":"response.output_text.delta","delta":"` + u.answerText + `"}`,
		`data: {"type":"response.completed","response":{"id":"resp_deg","model":"` + u.observedModel + `"}}`,
		"",
	}, "\n\n")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}, nil
}

func (u *degradationTestUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

type degradationAccountRepoStub struct {
	AccountRepository
	account     *Account
	schedulable []bool
}

func (r *degradationAccountRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	if r.account != nil && r.account.ID == id {
		return r.account, nil
	}
	return nil, ErrAccountNotFound
}

func (r *degradationAccountRepoStub) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	if r.account.Extra == nil {
		r.account.Extra = map[string]any{}
	}
	for k, v := range updates {
		r.account.Extra[k] = v
	}
	return nil
}

func (r *degradationAccountRepoStub) SetSchedulable(_ context.Context, _ int64, schedulable bool) error {
	r.account.Schedulable = schedulable
	r.schedulable = append(r.schedulable, schedulable)
	return nil
}

type degradationSettingRepoStub struct {
	SettingRepository
	values map[string]string
}

func (r *degradationSettingRepoStub) GetValue(_ context.Context, key string) (string, error) {
	v, ok := r.values[key]
	if !ok {
		return "", ErrSettingNotFound
	}
	return v, nil
}

func (r *degradationSettingRepoStub) Set(_ context.Context, key, value string) error {
	if r.values == nil {
		r.values = map[string]string{}
	}
	r.values[key] = value
	return nil
}

type degradationPlanRepoStub struct {
	plans  map[int64]*ScheduledTestPlan
	nextID int64
}

func (r *degradationPlanRepoStub) Create(_ context.Context, plan *ScheduledTestPlan) (*ScheduledTestPlan, error) {
	if r.plans == nil {
		r.plans = map[int64]*ScheduledTestPlan{}
	}
	r.nextID++
	cp := *plan
	cp.ID = r.nextID
	r.plans[cp.ID] = &cp
	out := cp
	return &out, nil
}

func (r *degradationPlanRepoStub) GetByID(_ context.Context, id int64) (*ScheduledTestPlan, error) {
	p := r.plans[id]
	cp := *p
	return &cp, nil
}

func (r *degradationPlanRepoStub) ListByAccountID(_ context.Context, accountID int64) ([]*ScheduledTestPlan, error) {
	var out []*ScheduledTestPlan
	for _, p := range r.plans {
		if p.AccountID == accountID {
			cp := *p
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *degradationPlanRepoStub) ListDue(_ context.Context, _ time.Time) ([]*ScheduledTestPlan, error) {
	return nil, nil
}

func (r *degradationPlanRepoStub) Update(_ context.Context, plan *ScheduledTestPlan) (*ScheduledTestPlan, error) {
	cp := *plan
	r.plans[cp.ID] = &cp
	out := cp
	return &out, nil
}

func (r *degradationPlanRepoStub) Delete(_ context.Context, id int64) error {
	delete(r.plans, id)
	return nil
}

func (r *degradationPlanRepoStub) UpdateAfterRun(_ context.Context, id int64, lastRunAt time.Time, nextRunAt time.Time) error {
	if p, ok := r.plans[id]; ok {
		p.LastRunAt = &lastRunAt
		p.NextRunAt = &nextRunAt
	}
	return nil
}

type degradationResultRepoStub struct {
	results []*ScheduledTestResult
}

func (r *degradationResultRepoStub) Create(_ context.Context, result *ScheduledTestResult) (*ScheduledTestResult, error) {
	cp := *result
	cp.ID = int64(len(r.results) + 1)
	r.results = append(r.results, &cp)
	return &cp, nil
}

func (r *degradationResultRepoStub) ListByPlanID(_ context.Context, _ int64, _ int) ([]*ScheduledTestResult, error) {
	return r.results, nil
}

func (r *degradationResultRepoStub) PruneOldResults(_ context.Context, _ int64, _ int) error {
	return nil
}

func TestScheduledDegradationCandy_AutoPauseAndAutoResume(t *testing.T) {
	ctx := context.Background()
	acc := &Account{
		ID:          77,
		Name:        "astra-oauth",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 2,
		Credentials: map[string]any{
			"access_token":       "tok",
			"chatgpt_account_id": "acct-77",
		},
		Extra: map[string]any{},
	}
	accRepo := &degradationAccountRepoStub{account: acc}
	upstream := &degradationTestUpstream{
		observedModel: "gpt-5.6-luna",
		answerText:    "21",
	}
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	testSvc := NewAccountTestService(accRepo, nil, nil, nil, nil, upstream, cfg, nil)

	settingRepo := &degradationSettingRepoStub{}
	planRepo := &degradationPlanRepoStub{}
	resultRepo := &degradationResultRepoStub{}
	schedSvc := NewScheduledTestService(planRepo, resultRepo)
	schedSvc.SetSettingRepo(settingRepo)
	runner := NewScheduledTestRunnerService(planRepo, schedSvc, testSvc, nil, cfg)

	plan, err := schedSvc.CreatePlan(ctx, &ScheduledTestPlan{
		AccountID:           acc.ID,
		ModelID:             "gpt-6.3-astra",
		CronExpression:      "*/30 * * * *",
		Enabled:             true,
		MaxResults:          20,
		AutoRecover:         true,
		TestMode:            AccountTestModeDegradationCandy,
		DegradedThreshold:   2,
		AutoPauseOnDegraded: true,
	})
	require.NoError(t, err)
	require.Equal(t, AccountTestModeDegradationCandy, plan.TestMode)
	require.Equal(t, 2, plan.DegradedThreshold)
	require.True(t, plan.AutoPauseOnDegraded)

	// Reload from repo to confirm settings hydration works across calls.
	loaded, err := schedSvc.GetPlan(ctx, plan.ID)
	require.NoError(t, err)
	require.Equal(t, AccountTestModeDegradationCandy, loaded.TestMode)
	require.Equal(t, 2, loaded.DegradedThreshold)
	require.True(t, loaded.AutoPauseOnDegraded)

	// Run 1: degraded due to model downgrade (gpt-6.3-astra -> gpt-5.6-luna). Streak=1 (< threshold=2), not paused yet.
	runner.runOnePlan(ctx, &ScheduledTestPlan{
		ID:             plan.ID,
		AccountID:      acc.ID,
		ModelID:        "gpt-6.3-astra",
		CronExpression: "*/30 * * * *",
		Enabled:        true,
		MaxResults:     20,
		AutoRecover:    true,
	})
	require.Contains(t, upstream.lastBody, "糖果")
	require.Len(t, resultRepo.results, 1)
	require.Equal(t, "failed", resultRepo.results[0].Status)
	require.Contains(t, resultRepo.results[0].ErrorMessage, "model_downgrade")
	require.True(t, acc.Schedulable)
	snap := ReadAccountDegradationSnapshot(acc)
	require.NotNil(t, snap)
	require.Equal(t, DegradationVerdictDegraded, snap.Verdict)
	require.Equal(t, 1, snap.ConsecutiveDegraded)
	require.False(t, snap.AutoPaused)

	// Run 2: second consecutive degraded -> auto-pauses account scheduling!
	runner.runOnePlan(ctx, &ScheduledTestPlan{
		ID:             plan.ID,
		AccountID:      acc.ID,
		ModelID:        "gpt-6.3-astra",
		CronExpression: "*/30 * * * *",
		Enabled:        true,
		MaxResults:     20,
		AutoRecover:    true,
	})
	require.False(t, acc.Schedulable)
	snap = ReadAccountDegradationSnapshot(acc)
	require.NotNil(t, snap)
	require.Equal(t, 2, snap.ConsecutiveDegraded)
	require.True(t, snap.AutoPaused)

	// Run 3: upstream returns matching model and correct candy answer -> normal + auto-resumes!
	upstream.observedModel = "gpt-6.3-astra"
	upstream.answerText = "21"
	runner.runOnePlan(ctx, &ScheduledTestPlan{
		ID:             plan.ID,
		AccountID:      acc.ID,
		ModelID:        "gpt-6.3-astra",
		CronExpression: "*/30 * * * *",
		Enabled:        true,
		MaxResults:     20,
		AutoRecover:    true,
	})
	require.True(t, acc.Schedulable)
	require.Len(t, resultRepo.results, 3)
	require.Equal(t, "success", resultRepo.results[2].Status)
	snap = ReadAccountDegradationSnapshot(acc)
	require.NotNil(t, snap)
	require.Equal(t, DegradationVerdictNormal, snap.Verdict)
	require.Equal(t, 0, snap.ConsecutiveDegraded)
	require.False(t, snap.AutoPaused)
}
