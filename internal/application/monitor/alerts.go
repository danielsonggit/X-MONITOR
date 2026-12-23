package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sudoHG/x-monitor/internal/domain"
	"github.com/sudoHG/x-monitor/internal/ports"
	"go.uber.org/zap"
)

const (
	accountCursorsStateKey = "account_cursors_v1"
	alertStateKey          = "alert_state_v1"
)

type alertState struct {
	ConsecutiveSearchFailures  int                  `json:"consecutive_search_failures"`
	AccountConsecutiveFailures map[string]int       `json:"account_consecutive_failures"`
	LastAlertAt                map[string]time.Time `json:"last_alert_at"`
	LastNotifiedDead           int64                `json:"last_notified_dead"`
}

func (s *Service) loadAccountCursors(ctx context.Context) (map[string]time.Time, error) {
	raw, ok, err := s.store.GetState(ctx, accountCursorsStateKey)
	if err != nil {
		return nil, err
	}
	cursors := make(map[string]time.Time)
	if !ok || strings.TrimSpace(raw) == "" {
		return cursors, nil
	}
	if err := json.Unmarshal([]byte(raw), &cursors); err != nil {
		s.logger.Warn("failed to decode account cursors state; resetting", zap.Error(err))
		return make(map[string]time.Time), nil
	}
	return cursors, nil
}

func (s *Service) saveAccountCursors(ctx context.Context, cursors map[string]time.Time, now time.Time) {
	encoded, err := json.Marshal(cursors)
	if err != nil {
		s.logger.Warn("failed to encode account cursors state", zap.Error(err))
		return
	}
	if err := s.store.SetState(ctx, accountCursorsStateKey, string(encoded), now); err != nil {
		s.logger.Warn("failed to persist account cursors state", zap.Error(err))
	}
}

func (s *Service) loadAlertState(ctx context.Context) alertState {
	state := alertState{
		AccountConsecutiveFailures: make(map[string]int),
		LastAlertAt:                make(map[string]time.Time),
	}
	raw, ok, err := s.store.GetState(ctx, alertStateKey)
	if err != nil {
		s.logger.Warn("failed to read alert state", zap.Error(err))
		return state
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return state
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		s.logger.Warn("failed to decode alert state; resetting", zap.Error(err))
		return alertState{
			AccountConsecutiveFailures: make(map[string]int),
			LastAlertAt:                make(map[string]time.Time),
		}
	}
	if state.AccountConsecutiveFailures == nil {
		state.AccountConsecutiveFailures = make(map[string]int)
	}
	if state.LastAlertAt == nil {
		state.LastAlertAt = make(map[string]time.Time)
	}
	return state
}

func (s *Service) saveAlertState(ctx context.Context, state alertState, now time.Time) {
	encoded, err := json.Marshal(state)
	if err != nil {
		s.logger.Warn("failed to encode alert state", zap.Error(err))
		return
	}
	if err := s.store.SetState(ctx, alertStateKey, string(encoded), now); err != nil {
		s.logger.Warn("failed to persist alert state", zap.Error(err))
	}
}

func (s *Service) alertThreshold() int {
	if s.cfg.Alerts.ConsecutiveFailureThreshold < 1 {
		return 2
	}
	return s.cfg.Alerts.ConsecutiveFailureThreshold
}

func (s *Service) cooldownElapsed(state alertState, key string, now time.Time) bool {
	last, ok := state.LastAlertAt[key]
	if !ok || last.IsZero() {
		return true
	}
	return now.Sub(last) >= s.cfg.Alerts.Cooldown
}

func (s *Service) sendAlert(ctx context.Context, text string) bool {
	if !s.cfg.Alerts.Enabled || s.notifier == nil || strings.TrimSpace(s.cfg.Telegram.ChatID) == "" {
		return false
	}
	if err := s.notifier.SendAlert(ctx, s.cfg.Telegram.ChatID, text); err != nil {
		s.logger.Warn("failed to send operational alert", zap.Error(err))
		return false
	}
	return true
}

func (s *Service) recordSearchFailure(ctx context.Context, now time.Time, errorCode, errorMessage string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	state := s.loadAlertState(ctx)
	state.ConsecutiveSearchFailures++
	const alertKey = "search_failure"
	if state.ConsecutiveSearchFailures >= s.alertThreshold() && s.cooldownElapsed(state, alertKey, now) {
		msg := fmt.Sprintf(
			"[x-monitor 告警] 数据源连续失败\nProvider：%s\n连续失败次数：%d\n错误码：%s\n错误详情：%s",
			s.providerName(),
			state.ConsecutiveSearchFailures,
			errorCode,
			truncateAlert(errorMessage),
		)
		if s.sendAlert(ctx, msg) {
			state.LastAlertAt[alertKey] = now.UTC()
		}
	}
	s.saveAlertState(ctx, state, now)
}

func (s *Service) recordSearchResult(ctx context.Context, now time.Time, succeeded []string, failed []ports.AccountFailure) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	state := s.loadAlertState(ctx)
	state.ConsecutiveSearchFailures = 0
	delete(state.LastAlertAt, "search_failure")

	for _, acc := range succeeded {
		key := strings.ToLower(domain.NormalizeAccount(acc))
		delete(state.AccountConsecutiveFailures, key)
		delete(state.LastAlertAt, "account_failure:"+key)
	}

	threshold := s.alertThreshold()
	for _, failure := range failed {
		key := strings.ToLower(domain.NormalizeAccount(failure.Account))
		state.AccountConsecutiveFailures[key]++
		count := state.AccountConsecutiveFailures[key]
		alertKey := "account_failure:" + key
		if (failure.Permanent || count >= threshold) && s.cooldownElapsed(state, alertKey, now) {
			kind := fmt.Sprintf("连续失败 %d 次", count)
			if failure.Permanent {
				kind = "账号不可用（永久错误）"
			}
			msg := fmt.Sprintf(
				"[x-monitor 告警] 账号抓取异常\n账号：%s\nProvider：%s\n类型：%s\n错误码：%s\n错误详情：%s",
				failure.Account,
				s.providerName(),
				kind,
				failure.Code,
				truncateAlert(failure.Message),
			)
			if s.sendAlert(ctx, msg) {
				state.LastAlertAt[alertKey] = now.UTC()
			}
		}
	}
	s.saveAlertState(ctx, state, now)
}

func (s *Service) checkDeadDeliveryAlerts(ctx context.Context, now time.Time) {
	status, err := s.store.ServiceStatus(ctx)
	if err != nil {
		s.logger.Warn("failed to check dead delivery status for alerts", zap.Error(err))
		return
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	state := s.loadAlertState(ctx)
	if status.DeadDeliveries < state.LastNotifiedDead {
		state.LastNotifiedDead = status.DeadDeliveries
		s.saveAlertState(ctx, state, now)
		return
	}
	if status.DeadDeliveries == state.LastNotifiedDead {
		return
	}
	const alertKey = "dead_deliveries"
	if s.cooldownElapsed(state, alertKey, now) {
		delta := status.DeadDeliveries - state.LastNotifiedDead
		msg := fmt.Sprintf(
			"[x-monitor 告警] Telegram 投递进入死信队列\n新增死信：%d 条\n累计死信：%d 条\n待重试：%d 条",
			delta,
			status.DeadDeliveries,
			status.RetryDeliveries,
		)
		if s.sendAlert(ctx, msg) {
			state.LastAlertAt[alertKey] = now.UTC()
			state.LastNotifiedDead = status.DeadDeliveries
		}
	}
	s.saveAlertState(ctx, state, now)
}

func (s *Service) providerName() string {
	if s.cfg.Monitor.Provider == "" {
		return "grok"
	}
	return s.cfg.Monitor.Provider
}

func truncateAlert(value string) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > 500 {
		return string(runes[:500]) + "…"
	}
	return value
}
