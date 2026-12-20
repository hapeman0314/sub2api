package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

var scheduledTestCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ScheduledTestService provides CRUD operations for scheduled test plans and results.
type ScheduledTestService struct {
	planRepo    ScheduledTestPlanRepository
	resultRepo  ScheduledTestResultRepository
	settingRepo SettingRepository
	configMu    sync.Mutex
}

// NewScheduledTestService creates a new ScheduledTestService.
func NewScheduledTestService(
	planRepo ScheduledTestPlanRepository,
	resultRepo ScheduledTestResultRepository,
) *ScheduledTestService {
	return &ScheduledTestService{
		planRepo:   planRepo,
		resultRepo: resultRepo,
	}
}

// SetSettingRepo installs the optional SettingRepository used to persist
// lightweight per-plan anti-degradation metadata without SQL schema changes.
func (s *ScheduledTestService) SetSettingRepo(settingRepo SettingRepository) {
	if s == nil {
		return
	}
	s.settingRepo = settingRepo
}

// CreatePlan validates the cron expression, computes next_run_at, and persists the plan.
func (s *ScheduledTestService) CreatePlan(ctx context.Context, plan *ScheduledTestPlan) (*ScheduledTestPlan, error) {
	nextRun, err := computeNextRun(plan.CronExpression, time.Now())
	if err != nil {
		return nil, fmt.Errorf("invalid cron expression: %w", err)
	}
	plan.NextRunAt = &nextRun

	if plan.MaxResults <= 0 {
		plan.MaxResults = 50
	}
	cfg := extractPlanDegradationConfig(plan)

	created, err := s.planRepo.Create(ctx, plan)
	if err != nil {
		return nil, err
	}
	if err := s.savePlanDegradationConfig(ctx, created.ID, cfg); err != nil {
		return nil, err
	}
	applyPlanDegradationConfig(created, cfg)
	return created, nil
}

// GetPlan retrieves a plan by ID.
func (s *ScheduledTestService) GetPlan(ctx context.Context, id int64) (*ScheduledTestPlan, error) {
	plan, err := s.planRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	s.HydratePlan(ctx, plan)
	return plan, nil
}

// ListPlansByAccount returns all plans for a given account.
func (s *ScheduledTestService) ListPlansByAccount(ctx context.Context, accountID int64) ([]*ScheduledTestPlan, error) {
	plans, err := s.planRepo.ListByAccountID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	s.HydratePlans(ctx, plans)
	return plans, nil
}

// UpdatePlan validates cron and updates the plan.
func (s *ScheduledTestService) UpdatePlan(ctx context.Context, plan *ScheduledTestPlan) (*ScheduledTestPlan, error) {
	nextRun, err := computeNextRun(plan.CronExpression, time.Now())
	if err != nil {
		return nil, fmt.Errorf("invalid cron expression: %w", err)
	}
	plan.NextRunAt = &nextRun
	cfg := extractPlanDegradationConfig(plan)

	updated, err := s.planRepo.Update(ctx, plan)
	if err != nil {
		return nil, err
	}
	if err := s.savePlanDegradationConfig(ctx, updated.ID, cfg); err != nil {
		return nil, err
	}
	applyPlanDegradationConfig(updated, cfg)
	return updated, nil
}

// DeletePlan removes a plan and its results (via CASCADE).
func (s *ScheduledTestService) DeletePlan(ctx context.Context, id int64) error {
	if err := s.planRepo.Delete(ctx, id); err != nil {
		return err
	}
	_ = s.deletePlanDegradationConfig(ctx, id)
	return nil
}

// HydratePlan attaches stored anti-degradation config to a single plan.
func (s *ScheduledTestService) HydratePlan(ctx context.Context, plan *ScheduledTestPlan) {
	if s == nil || plan == nil {
		return
	}
	s.HydratePlans(ctx, []*ScheduledTestPlan{plan})
}

// HydratePlans attaches stored anti-degradation configs to a slice of plans.
func (s *ScheduledTestService) HydratePlans(ctx context.Context, plans []*ScheduledTestPlan) {
	if s == nil || len(plans) == 0 {
		return
	}
	configs := s.loadAllPlanDegradationConfigs(ctx)
	for _, p := range plans {
		if p == nil {
			continue
		}
		if cfg, ok := configs[strconv.FormatInt(p.ID, 10)]; ok {
			applyPlanDegradationConfig(p, cfg)
		} else if p.TestMode == "" {
			p.TestMode = AccountTestModeDefault
		}
	}
}

func extractPlanDegradationConfig(plan *ScheduledTestPlan) ScheduledTestPlanDegradationConfig {
	if plan == nil {
		return ScheduledTestPlanDegradationConfig{TestMode: AccountTestModeDefault}
	}
	mode := normalizeScheduledTestMode(plan.TestMode)
	if !IsDegradationTestMode(mode) {
		return ScheduledTestPlanDegradationConfig{TestMode: AccountTestModeDefault}
	}
	return ScheduledTestPlanDegradationConfig{
		TestMode:            mode,
		DegradedThreshold:   normalizeDegradedThreshold(plan.DegradedThreshold),
		AutoPauseOnDegraded: plan.AutoPauseOnDegraded,
	}
}

func applyPlanDegradationConfig(plan *ScheduledTestPlan, cfg ScheduledTestPlanDegradationConfig) {
	if plan == nil {
		return
	}
	mode := normalizeScheduledTestMode(cfg.TestMode)
	plan.TestMode = mode
	if IsDegradationTestMode(mode) {
		plan.DegradedThreshold = normalizeDegradedThreshold(cfg.DegradedThreshold)
		plan.AutoPauseOnDegraded = cfg.AutoPauseOnDegraded
	} else {
		plan.DegradedThreshold = 0
		plan.AutoPauseOnDegraded = false
	}
}

func (s *ScheduledTestService) loadAllPlanDegradationConfigs(ctx context.Context) map[string]ScheduledTestPlanDegradationConfig {
	if s == nil || s.settingRepo == nil {
		return nil
	}
	raw, err := s.settingRepo.GetValue(ctx, SettingKeyScheduledTestPlanConfigs)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out map[string]ScheduledTestPlanDegradationConfig
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

func (s *ScheduledTestService) savePlanDegradationConfig(ctx context.Context, planID int64, cfg ScheduledTestPlanDegradationConfig) error {
	if s == nil || s.settingRepo == nil || planID <= 0 {
		return nil
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()

	all := s.loadAllPlanDegradationConfigs(ctx)
	if all == nil {
		all = make(map[string]ScheduledTestPlanDegradationConfig)
	}
	key := strconv.FormatInt(planID, 10)
	if IsDegradationTestMode(cfg.TestMode) {
		all[key] = cfg
	} else {
		delete(all, key)
	}
	encoded, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return s.settingRepo.Set(ctx, SettingKeyScheduledTestPlanConfigs, string(encoded))
}

func (s *ScheduledTestService) deletePlanDegradationConfig(ctx context.Context, planID int64) error {
	if s == nil || s.settingRepo == nil || planID <= 0 {
		return nil
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()

	all := s.loadAllPlanDegradationConfigs(ctx)
	if len(all) == 0 {
		return nil
	}
	key := strconv.FormatInt(planID, 10)
	if _, exists := all[key]; !exists {
		return nil
	}
	delete(all, key)
	encoded, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return s.settingRepo.Set(ctx, SettingKeyScheduledTestPlanConfigs, string(encoded))
}

// ListResults returns the most recent results for a plan.
func (s *ScheduledTestService) ListResults(ctx context.Context, planID int64, limit int) ([]*ScheduledTestResult, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.resultRepo.ListByPlanID(ctx, planID, limit)
}

// SaveResult inserts a result and prunes old entries beyond maxResults.
func (s *ScheduledTestService) SaveResult(ctx context.Context, planID int64, maxResults int, result *ScheduledTestResult) error {
	result.PlanID = planID
	if _, err := s.resultRepo.Create(ctx, result); err != nil {
		return err
	}
	return s.resultRepo.PruneOldResults(ctx, planID, maxResults)
}

func computeNextRun(cronExpr string, from time.Time) (time.Time, error) {
	sched, err := scheduledTestCronParser.Parse(cronExpr)
	if err != nil {
		return time.Time{}, err
	}
	return sched.Next(from), nil
}
