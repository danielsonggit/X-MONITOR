package monitor

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/sudoHG/x-monitor/internal/adapters/sqlite"
	"github.com/sudoHG/x-monitor/internal/application/delivery"
	"github.com/sudoHG/x-monitor/internal/domain"
	"github.com/sudoHG/x-monitor/internal/infrastructure/config"
	"github.com/sudoHG/x-monitor/internal/ports"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type testLifecycle struct {
	hooks []fx.Hook
}

func (l *testLifecycle) Append(hook fx.Hook) {
	l.hooks = append(l.hooks, hook)
}

type fakeSearcher struct {
	mu       sync.Mutex
	requests []ports.SearchRequest
	fn       func(ports.SearchRequest) (ports.SearchResult, error)
}

func (s *fakeSearcher) Search(
	_ context.Context,
	request ports.SearchRequest,
) (ports.SearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	if s.fn != nil {
		return s.fn(request)
	}
	published := request.WindowEnd.Add(-30 * time.Minute)
	return ports.SearchResult{
		RunID:             "grok-test-run",
		SucceededAccounts: append([]string(nil), request.Accounts...),
		Posts: []domain.Post{{
			StatusURL:    "https://x.com/CryptoDinduz/status/100",
			StatusID:     "100",
			Account:      "@CryptoDinduz",
			ContentType:  domain.ContentTypeOriginal,
			PublishedAt:  &published,
			OriginalText: "test",
			SummaryZH:    "集成测试摘要。",
			RawJSON:      `{}`,
		}},
	}, nil
}

func (s *fakeSearcher) Check(context.Context) error {
	return nil
}

type fakeNotifier struct {
	mu            sync.Mutex
	notifications []domain.Notification
	alerts        []string
	sendErr       error
}

func (n *fakeNotifier) Send(
	_ context.Context,
	notification domain.Notification,
) (domain.Receipt, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.sendErr != nil {
		return domain.Receipt{}, n.sendErr
	}
	n.notifications = append(n.notifications, notification)
	return domain.Receipt{
		MessageID: int64(len(n.notifications)),
		SentAt:    time.Now().UTC(),
	}, nil
}

func (n *fakeNotifier) SendAlert(_ context.Context, _, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.alerts = append(n.alerts, text)
	return nil
}

func (n *fakeNotifier) Check(context.Context) error {
	return nil
}

type fakeLocker struct{}

func (fakeLocker) TryLock(context.Context) (func() error, bool, error) {
	return func() error { return nil }, true, nil
}

func TestRunOncePersistsDeduplicatesAndDispatches(t *testing.T) {
	temp := t.TempDir()
	cfg := config.Config{
		Monitor: config.Monitor{
			Provider:             "fxtwitter",
			Accounts:             []string{"@CryptoDinduz"},
			ContentTypes:         []string{"original", "reply", "repost"},
			NormalWindow:         2 * time.Hour,
			FirstRunReportWindow: time.Hour,
			RecoveryMaxWindow:    24 * time.Hour,
			RecoveryOverlap:      15 * time.Minute,
		},
		Grok: config.Grok{Depth: "quick"},
		Telegram: config.Telegram{
			ChatID:        "-100123",
			MaxAttempts:   8,
			Lease:         15 * time.Minute,
			RetryInterval: 5 * time.Minute,
		},
		Alerts: config.Alerts{
			Enabled:                     true,
			ConsecutiveFailureThreshold: 2,
			Cooldown:                    6 * time.Hour,
		},
		Storage: config.Storage{
			Database: filepath.Join(temp, "x-monitor.db"),
		},
	}
	store, err := sqlite.New(&testLifecycle{}, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	searcher := &fakeSearcher{}
	notifier := &fakeNotifier{}
	dispatcher := delivery.New(cfg, store, notifier, zap.NewNop())
	service := New(cfg, store, searcher, fakeLocker{}, dispatcher, notifier, zap.NewNop())

	require.NoError(t, service.RunOnce(context.Background(), domain.TriggerManual))
	require.NoError(t, service.RunOnce(context.Background(), domain.TriggerManual))

	notifier.mu.Lock()
	require.Len(t, notifier.notifications, 1, "same status URL must only be sent once")
	require.Equal(t, "https://x.com/CryptoDinduz/status/100",
		notifier.notifications[0].Post.StatusURL)
	require.Empty(t, notifier.alerts)
	notifier.mu.Unlock()

	status, err := service.Status(context.Background())
	require.NoError(t, err)
	require.NotNil(t, status.LastRun)
	require.Equal(t, domain.RunStatusSucceeded, status.LastRun.Status)
	require.Equal(t, int64(0), status.LastRun.PostsNew)
	require.Equal(t, int64(0), status.PendingDeliveries)

	searcher.mu.Lock()
	require.Len(t, searcher.requests, 2)
	require.Equal(t, 2*time.Hour,
		searcher.requests[0].WindowEnd.Sub(searcher.requests[0].WindowStart))
	require.Equal(t, []domain.ContentType{
		domain.ContentTypeOriginal,
		domain.ContentTypeReply,
		domain.ContentTypeRepost,
	}, searcher.requests[0].ContentTypes)
	searcher.mu.Unlock()
}

func TestPerAccountCursorsIsolateSingleBrokenAccountAndRespectCooldown(t *testing.T) {
	temp := t.TempDir()
	cfg := config.Config{
		Monitor: config.Monitor{
			Provider:             "fxtwitter",
			Accounts:             []string{"@healthy", "@broken"},
			ContentTypes:         []string{"original", "reply", "repost"},
			NormalWindow:         2 * time.Hour,
			FirstRunReportWindow: time.Hour,
			RecoveryMaxWindow:    24 * time.Hour,
			RecoveryOverlap:      15 * time.Minute,
		},
		Telegram: config.Telegram{
			ChatID:        "-100123",
			MaxAttempts:   8,
			Lease:         15 * time.Minute,
			RetryInterval: 5 * time.Minute,
		},
		Alerts: config.Alerts{
			Enabled:                     true,
			ConsecutiveFailureThreshold: 2,
			Cooldown:                    6 * time.Hour,
		},
		Storage: config.Storage{
			Database: filepath.Join(temp, "x-monitor.db"),
		},
	}
	store, err := sqlite.New(&testLifecycle{}, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	currentTime := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	searcher := &fakeSearcher{
		fn: func(_ ports.SearchRequest) (ports.SearchResult, error) {
			return ports.SearchResult{
				RunID:             "fx-partial",
				Partial:           true,
				SucceededAccounts: []string{"@healthy"},
				FailedAccounts: []ports.AccountFailure{{
					Account:   "@broken",
					Code:      "account_not_found",
					Message:   "fxtwitter status 404 (code 404): User not found",
					Permanent: true,
				}},
			}, nil
		},
	}
	notifier := &fakeNotifier{}
	dispatcher := delivery.New(cfg, store, notifier, zap.NewNop())
	service := New(cfg, store, searcher, fakeLocker{}, dispatcher, notifier, zap.NewNop())
	service.nowFunc = func() time.Time { return currentTime }

	// Run 1 at T=0: both start at 2h window; @broken triggers immediate permanent alert.
	require.NoError(t, service.RunOnce(context.Background(), domain.TriggerScheduled))
	require.Len(t, notifier.alerts, 1)
	require.Contains(t, notifier.alerts[0], "@broken")

	// Advance 2h -> Run 2: @healthy cursor advanced at T=0 so its window stays 2h;
	// @broken alert is suppressed by 6h cooldown.
	currentTime = currentTime.Add(2 * time.Hour)
	require.NoError(t, service.RunOnce(context.Background(), domain.TriggerScheduled))
	require.Len(t, notifier.alerts, 1)

	// Advance another 8h (T=10h) -> Run 3: @healthy was updated at T=2h (8h ago -> 8h+15m),
	// now let's run again at T=12h (2h after T=10h): @healthy MUST be back to 2h window!
	currentTime = currentTime.Add(8 * time.Hour)
	require.NoError(t, service.RunOnce(context.Background(), domain.TriggerScheduled))
	// Cooldown (6h) elapsed between T=0 and T=10h -> second alert sent.
	require.Len(t, notifier.alerts, 2)

	currentTime = currentTime.Add(2 * time.Hour)
	require.NoError(t, service.RunOnce(context.Background(), domain.TriggerScheduled))

	lastReq := searcher.requests[len(searcher.requests)-1]
	require.Equal(t, 2*time.Hour, lastReq.WindowEnd.Sub(lastReq.AccountWindowStart["@healthy"]),
		"healthy account cursor must advance independently despite partial runs")
}

func TestConsecutiveSearchFailuresAlertAndStillDispatchPending(t *testing.T) {
	temp := t.TempDir()
	cfg := config.Config{
		Monitor: config.Monitor{
			Provider:             "fxtwitter",
			Accounts:             []string{"@lookonchain"},
			ContentTypes:         []string{"original"},
			NormalWindow:         2 * time.Hour,
			FirstRunReportWindow: time.Hour,
			RecoveryMaxWindow:    24 * time.Hour,
			RecoveryOverlap:      15 * time.Minute,
		},
		Telegram: config.Telegram{
			ChatID:        "-100123",
			MaxAttempts:   8,
			Lease:         15 * time.Minute,
			RetryInterval: 5 * time.Minute,
		},
		Alerts: config.Alerts{
			Enabled:                     true,
			ConsecutiveFailureThreshold: 2,
			Cooldown:                    6 * time.Hour,
		},
		Storage: config.Storage{
			Database: filepath.Join(temp, "x-monitor.db"),
		},
	}
	store, err := sqlite.New(&testLifecycle{}, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	// Seed one pending delivery in SQLite before search starts failing.
	now := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	require.NoError(t, store.SyncAccounts(context.Background(), cfg.Monitor.Accounts))
	require.NoError(t, store.StartRun(context.Background(), domain.Run{
		ID:         "seed-run",
		Trigger:    domain.TriggerManual,
		StartedAt:  now.Add(-time.Hour),
		WindowFrom: now.Add(-3 * time.Hour),
		WindowTo:   now.Add(-time.Hour),
		Status:     domain.RunStatusRunning,
	}))
	pub := now.Add(-90 * time.Minute)
	_, err = store.InsertPostsAndDeliveries(context.Background(), "seed-run", []domain.Post{{
		StatusURL:    "https://x.com/lookonchain/status/900",
		StatusID:     "900",
		Account:      "@lookonchain",
		ContentType:  domain.ContentTypeOriginal,
		PublishedAt:  &pub,
		OriginalText: "pending before outage",
		RawJSON:      `{}`,
	}}, cfg.Telegram.ChatID, now.Add(-time.Hour), nil)
	require.NoError(t, err)

	searcher := &fakeSearcher{
		fn: func(_ ports.SearchRequest) (ports.SearchResult, error) {
			return ports.SearchResult{}, &domain.SearchError{
				Code:    "fxtwitter_request_failed",
				Message: "FxTwitter failed for all monitored accounts",
				Cause:   errors.New("upstream 503"),
			}
		},
	}
	notifier := &fakeNotifier{}
	dispatcher := delivery.New(cfg, store, notifier, zap.NewNop())
	service := New(cfg, store, searcher, fakeLocker{}, dispatcher, notifier, zap.NewNop())
	service.nowFunc = func() time.Time { return now }

	// Failure #1: below threshold (2), no alert yet, but pending delivery IS dispatched!
	require.Error(t, service.RunOnce(context.Background(), domain.TriggerScheduled))
	require.Len(t, notifier.notifications, 1)
	require.Empty(t, notifier.alerts)

	// Failure #2: hits threshold (2) -> alert sent.
	now = now.Add(2 * time.Hour)
	require.Error(t, service.RunOnce(context.Background(), domain.TriggerScheduled))
	require.Len(t, notifier.alerts, 1)
	require.Contains(t, notifier.alerts[0], "数据源连续失败")

	// Failure #3 within cooldown -> suppressed.
	now = now.Add(2 * time.Hour)
	require.Error(t, service.RunOnce(context.Background(), domain.TriggerScheduled))
	require.Len(t, notifier.alerts, 1)
}

func TestDeadDeliveryTriggersAlertOncePerIncrease(t *testing.T) {
	temp := t.TempDir()
	cfg := config.Config{
		Monitor: config.Monitor{
			Provider:             "fxtwitter",
			Accounts:             []string{"@lookonchain"},
			ContentTypes:         []string{"original"},
			NormalWindow:         2 * time.Hour,
			FirstRunReportWindow: time.Hour,
			RecoveryMaxWindow:    24 * time.Hour,
			RecoveryOverlap:      15 * time.Minute,
		},
		Telegram: config.Telegram{
			ChatID:        "-100123",
			MaxAttempts:   1,
			Lease:         15 * time.Minute,
			RetryInterval: 5 * time.Minute,
		},
		Alerts: config.Alerts{
			Enabled:                     true,
			ConsecutiveFailureThreshold: 2,
			Cooldown:                    6 * time.Hour,
		},
		Storage: config.Storage{
			Database: filepath.Join(temp, "x-monitor.db"),
		},
	}
	store, err := sqlite.New(&testLifecycle{}, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	now := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	searcher := &fakeSearcher{
		fn: func(req ports.SearchRequest) (ports.SearchResult, error) {
			pub := req.WindowEnd.Add(-10 * time.Minute)
			return ports.SearchResult{
				RunID:             "fx-1",
				SucceededAccounts: req.Accounts,
				Posts: []domain.Post{{
					StatusURL:    "https://x.com/lookonchain/status/901",
					StatusID:     "901",
					Account:      "@lookonchain",
					ContentType:  domain.ContentTypeOriginal,
					PublishedAt:  &pub,
					OriginalText: "will fail permanently",
					RawJSON:      `{}`,
				}},
			}, nil
		},
	}
	notifier := &fakeNotifier{
		sendErr: &domain.NotificationError{
			Cause:       errors.New("bad request"),
			IsPermanent: true,
		},
	}
	dispatcher := delivery.New(cfg, store, notifier, zap.NewNop())
	service := New(cfg, store, searcher, fakeLocker{}, dispatcher, notifier, zap.NewNop())
	service.nowFunc = func() time.Time { return now }

	require.NoError(t, service.RunOnce(context.Background(), domain.TriggerScheduled))
	require.Len(t, notifier.alerts, 1)
	require.Contains(t, notifier.alerts[0], "死信队列")

	// Second dispatch with no new dead deliveries must not re-alert.
	_, err = service.DispatchPending(context.Background())
	require.NoError(t, err)
	require.Len(t, notifier.alerts, 1)
}

func TestCalculateWindowRecoversAfterDowntimeWithinCap(t *testing.T) {
	t.Parallel()

	service := &Service{cfg: config.Config{Monitor: config.Monitor{
		NormalWindow:      2 * time.Hour,
		RecoveryMaxWindow: 24 * time.Hour,
		RecoveryOverlap:   15 * time.Minute,
	}}}
	now := time.Date(2026, 7, 31, 2, 0, 0, 0, time.UTC)
	completed := now.Add(-30 * time.Hour)

	start, firstRun := service.calculateWindow(now, &domain.Run{Completed: &completed})

	require.False(t, firstRun)
	require.Equal(t, now.Add(-24*time.Hour), start)
}
