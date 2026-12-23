package monitor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sudoHG/x-monitor/internal/domain"
	"github.com/sudoHG/x-monitor/internal/infrastructure/config"
	"github.com/sudoHG/x-monitor/internal/ports"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type Service struct {
	cfg        config.Config
	store      ports.Store
	searcher   ports.Searcher
	locker     ports.RunLocker
	dispatcher ports.DeliveryDispatcher
	notifier   ports.Notifier
	logger     *zap.Logger
	nowFunc    func() time.Time
	stateMu    sync.Mutex
}

var Module = fx.Module("monitor", fx.Provide(New))

func New(
	cfg config.Config,
	store ports.Store,
	searcher ports.Searcher,
	locker ports.RunLocker,
	dispatcher ports.DeliveryDispatcher,
	notifier ports.Notifier,
	logger *zap.Logger,
) *Service {
	return &Service{
		cfg:        cfg,
		store:      store,
		searcher:   searcher,
		locker:     locker,
		dispatcher: dispatcher,
		notifier:   notifier,
		logger:     logger.Named("monitor"),
		nowFunc:    time.Now,
	}
}

func (s *Service) RunOnce(ctx context.Context, trigger domain.TriggerType) error {
	unlock, acquired, err := s.locker.TryLock(ctx)
	if err != nil {
		return err
	}
	if !acquired {
		s.logger.Warn("monitor run skipped because another run is active",
			zap.String("trigger", string(trigger)),
		)
		return nil
	}
	defer func() {
		if err := unlock(); err != nil {
			s.logger.Error("failed to release monitor lock", zap.Error(err))
		}
	}()
	if err := s.store.SyncAccounts(ctx, s.cfg.Monitor.Accounts); err != nil {
		return err
	}
	now := s.now().UTC()
	lastSuccess, err := s.store.LastSuccessfulRun(ctx)
	if err != nil {
		return err
	}
	cursors, err := s.loadAccountCursors(ctx)
	if err != nil {
		return err
	}
	windowStart, accountWindows, firstRun := s.calculateWindows(now, lastSuccess, cursors)
	run := domain.Run{
		ID:         uuid.NewString(),
		Trigger:    trigger,
		StartedAt:  now,
		WindowFrom: windowStart,
		WindowTo:   now,
		Status:     domain.RunStatusRunning,
	}
	if trigger == domain.TriggerScheduled {
		scheduled := now
		run.Scheduled = &scheduled
	}
	if err := s.store.StartRun(ctx, run); err != nil {
		return fmt.Errorf("start monitor run: %w", err)
	}
	started := s.now()
	result, err := s.searcher.Search(ctx, ports.SearchRequest{
		Accounts:           s.cfg.Monitor.Accounts,
		AccountWindowStart: accountWindows,
		ContentTypes:       configuredContentTypes(s.cfg.Monitor.ContentTypes),
		WindowStart:        windowStart,
		WindowEnd:          now,
		Depth:              s.cfg.Grok.Depth,
	})
	if err != nil {
		run.Status = domain.RunStatusFailed
		run.ErrorCode, run.Error = classifySearchError(err)
		completed := s.now().UTC()
		run.Completed = &completed
		if completeErr := s.store.CompleteRun(ctx, run); completeErr != nil {
			return errors.Join(err, completeErr)
		}
		s.recordSearchFailure(ctx, completed, run.ErrorCode, run.Error)
		if _, dispatchErr := s.DispatchPending(ctx); dispatchErr != nil {
			s.logger.Warn("failed to dispatch pending deliveries after search error", zap.Error(dispatchErr))
		}
		return err
	}
	run.GrokRunID = result.RunID
	run.PostsFound = int64(len(result.Posts))
	sortPosts(result.Posts)
	var deliveryCutoff *time.Time
	if firstRun {
		cutoff := now.Add(-s.cfg.Monitor.FirstRunReportWindow)
		deliveryCutoff = &cutoff
	}
	inserted, err := s.store.InsertPostsAndDeliveries(
		ctx,
		run.ID,
		result.Posts,
		s.cfg.Telegram.ChatID,
		s.now().UTC(),
		deliveryCutoff,
	)
	if err != nil {
		run.Status = domain.RunStatusFailed
		run.ErrorCode = "storage_failed"
		run.Error = truncate(err.Error())
		completed := s.now().UTC()
		run.Completed = &completed
		if completeErr := s.store.CompleteRun(ctx, run); completeErr != nil {
			return errors.Join(err, completeErr)
		}
		return err
	}
	run.PostsNew = int64(len(inserted))

	succeededAccounts := result.SucceededAccounts
	if len(succeededAccounts) == 0 && !result.Partial {
		succeededAccounts = s.cfg.Monitor.Accounts
	}
	if len(succeededAccounts) > 0 {
		for _, acc := range succeededAccounts {
			cursors[strings.ToLower(domain.NormalizeAccount(acc))] = now
		}
		s.saveAccountCursors(ctx, cursors, s.now().UTC())
	}

	sent, dispatchErr := s.DispatchPending(ctx)
	run.Sent = sent
	run.Status = domain.RunStatusSucceeded
	if result.Partial {
		run.Status = domain.RunStatusPartial
		run.ErrorCode = "search_partial_result"
		run.Error = formatPartialError(result.FailedAccounts)
	}
	if dispatchErr != nil {
		run.Status = domain.RunStatusPartial
		run.ErrorCode = "delivery_dispatch_failed"
		run.Error = truncate(dispatchErr.Error())
	}
	completed := s.now().UTC()
	run.Completed = &completed
	if err := s.store.CompleteRun(ctx, run); err != nil {
		return fmt.Errorf("complete monitor run: %w", err)
	}
	s.recordSearchResult(ctx, completed, succeededAccounts, result.FailedAccounts)
	s.logger.Info("monitor run completed",
		zap.String("run_id", run.ID),
		zap.String("status", string(run.Status)),
		zap.Time("window_start", windowStart),
		zap.Time("window_end", now),
		zap.Int64("posts_found", run.PostsFound),
		zap.Int64("posts_new", run.PostsNew),
		zap.Int64("notifications_sent", run.Sent),
		zap.Duration("duration", s.now().Sub(started)),
	)
	return dispatchErr
}

func (s *Service) DispatchPending(ctx context.Context) (int64, error) {
	sent, err := s.dispatcher.Dispatch(ctx)
	s.checkDeadDeliveryAlerts(ctx, s.now().UTC())
	return sent, err
}

func (s *Service) Status(ctx context.Context) (domain.ServiceStatus, error) {
	return s.store.ServiceStatus(ctx)
}

func (s *Service) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *Service) calculateWindows(
	now time.Time,
	lastSuccess *domain.Run,
	cursors map[string]time.Time,
) (time.Time, map[string]time.Time, bool) {
	firstRun := (lastSuccess == nil || lastSuccess.Completed == nil) && len(cursors) == 0
	accountWindows := make(map[string]time.Time, len(s.cfg.Monitor.Accounts))
	var earliest time.Time
	for _, rawAccount := range s.cfg.Monitor.Accounts {
		key := strings.ToLower(domain.NormalizeAccount(rawAccount))
		var accountLast *domain.Run
		if ts, ok := cursors[key]; ok && !ts.IsZero() {
			t := ts.UTC()
			accountLast = &domain.Run{Completed: &t}
		} else if lastSuccess != nil && lastSuccess.Completed != nil {
			accountLast = lastSuccess
		}
		start, _ := s.calculateWindow(now, accountLast)
		accountWindows[key] = start
		if earliest.IsZero() || start.Before(earliest) {
			earliest = start
		}
	}
	if earliest.IsZero() {
		earliest, _ = s.calculateWindow(now, lastSuccess)
	}
	return earliest, accountWindows, firstRun
}

func formatPartialError(failures []ports.AccountFailure) string {
	if len(failures) == 0 {
		return "Search provider returned usable output but execution was partial"
	}
	parts := make([]string, 0, len(failures))
	for _, failure := range failures {
		parts = append(parts, fmt.Sprintf("%s(%s)", failure.Account, failure.Code))
	}
	return truncate("Partial search failure for accounts: " + strings.Join(parts, ", "))
}

func (s *Service) calculateWindow(now time.Time, lastSuccess *domain.Run) (time.Time, bool) {
	normal := now.Add(-s.cfg.Monitor.NormalWindow)
	if lastSuccess == nil || lastSuccess.Completed == nil {
		return normal, true
	}
	if now.Sub(*lastSuccess.Completed) <= s.cfg.Monitor.NormalWindow {
		return normal, false
	}
	start := lastSuccess.Completed.Add(-s.cfg.Monitor.RecoveryOverlap)
	earliest := now.Add(-s.cfg.Monitor.RecoveryMaxWindow)
	if start.Before(earliest) {
		start = earliest
	}
	return start, false
}

func classifySearchError(err error) (string, string) {
	var searchError *domain.SearchError
	if errors.As(err, &searchError) {
		return searchError.Code, truncate(searchError.Error())
	}
	return "search_failed", truncate(err.Error())
}

func sortPosts(posts []domain.Post) {
	sort.SliceStable(posts, func(left, right int) bool {
		if posts[left].PublishedAt == nil {
			return false
		}
		if posts[right].PublishedAt == nil {
			return true
		}
		return posts[left].PublishedAt.Before(*posts[right].PublishedAt)
	})
}

func configuredContentTypes(values []string) []domain.ContentType {
	result := make([]domain.ContentType, 0, len(values))
	for _, value := range values {
		result = append(result, domain.ParseContentType(value))
	}
	return result
}

func truncate(value string) string {
	if len(value) > 4000 {
		return value[:4000]
	}
	return value
}
