package fxtwitter

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/sudoHG/x-monitor/internal/domain"
	"github.com/sudoHG/x-monitor/internal/infrastructure/config"
	"github.com/sudoHG/x-monitor/internal/ports"
	"go.uber.org/zap"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(statusCode int, body string) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestSearchFiltersParentContextClassifiesTypesAndPaginates(t *testing.T) {
	t.Parallel()

	windowEnd := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	windowStart := windowEnd.Add(-2 * time.Hour)

	var requests int32
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&requests, 1)
			require.Equal(t, "x-monitor-test/1.0", r.Header.Get("User-Agent"))
			require.Equal(t, "/2/profile/theunipcs/statuses", r.URL.Path)
			require.Equal(t, "1", r.URL.Query().Get("with_replies"))

			cursor := r.URL.Query().Get("cursor")
			if cursor == "" {
				return jsonResponse(http.StatusOK, `{
				  "code": 200,
				  "results": [
				    {
				      "id": "1001",
				      "url": "https://x.com/GiggleAcademy/status/1001",
				      "text": "parent tweet that must be ignored",
				      "created_timestamp": 1797977150,
				      "author": {"screen_name": "GiggleAcademy"},
				      "replying_to": null,
				      "reposted_by": null
				    },
				    {
				      "id": "1002",
				      "url": "https://x.com/theunipcs/status/1002",
				      "text": "@GiggleAcademy interesting",
				      "created_timestamp": 1797977707,
				      "author": {"screen_name": "theunipcs"},
				      "replying_to": {"screen_name": "GiggleAcademy", "status": "1001"},
				      "reposted_by": null
				    },
				    {
				      "id": "1003",
				      "url": "https://x.com/RaikageCrypt/status/1003",
				      "text": "older post reposted recently",
				      "created_timestamp": 1797941979,
				      "author": {"screen_name": "RaikageCrypt"},
				      "replying_to": null,
				      "reposted_by": {"screen_name": "theunipcs"}
				    },
				    {
				      "id": "1004",
				      "url": "https://x.com/theunipcs/status/1004",
				      "text": "quoting someone",
				      "created_timestamp": 1797976200,
				      "author": {"screen_name": "theunipcs"},
				      "quote": {"id": "999", "text": "quoted body", "author": {"screen_name": "other"}},
				      "replying_to": null,
				      "reposted_by": null
				    }
				  ],
				  "cursor": {"top": "t1", "bottom": "page-2"}
				}`), nil
			}

			require.Equal(t, "page-2", cursor)
			return jsonResponse(http.StatusOK, `{
			  "code": 200,
			  "results": [
			    {
			      "id": "1005",
			      "url": "https://x.com/theunipcs/status/1005",
			      "text": "original within window",
			      "created_timestamp": 1797974000,
			      "author": {"screen_name": "theunipcs"},
			      "replying_to": null,
			      "reposted_by": null
			    },
			    {
			      "id": "1006",
			      "url": "https://x.com/theunipcs/status/1006",
			      "text": "too old 1",
			      "created_timestamp": 1797960000,
			      "author": {"screen_name": "theunipcs"},
			      "replying_to": null,
			      "reposted_by": null
			    },
			    {
			      "id": "1007",
			      "url": "https://x.com/theunipcs/status/1007",
			      "text": "too old 2",
			      "created_timestamp": 1797950000,
			      "author": {"screen_name": "theunipcs"},
			      "replying_to": null,
			      "reposted_by": null
			    },
			    {
			      "id": "1008",
			      "url": "https://x.com/someone/status/1008",
			      "text": "old repost after window watermark",
			      "created_timestamp": 1797945000,
			      "author": {"screen_name": "someone"},
			      "replying_to": null,
			      "reposted_by": {"screen_name": "theunipcs"}
			    }
			  ],
			  "cursor": {"top": "t2", "bottom": "page-3"}
			}`), nil
		}),
	}

	client := NewWithHTTPClient(config.Config{
		FxTwitter: config.FxTwitter{
			BaseURL:      "https://fxtwitter.invalid",
			Timeout:      5 * time.Second,
			MaxPages:     3,
			RequestDelay: 0,
			UserAgent:    "x-monitor-test/1.0",
		},
	}, httpClient, zap.NewNop())

	result, err := client.Search(context.Background(), ports.SearchRequest{
		Accounts:     []string{"@theunipcs"},
		ContentTypes: []domain.ContentType{domain.ContentTypeOriginal, domain.ContentTypeReply, domain.ContentTypeRepost},
		WindowStart:  windowStart,
		WindowEnd:    windowEnd,
	})

	require.NoError(t, err)
	require.False(t, result.Partial)
	require.Equal(t, int32(2), atomic.LoadInt32(&requests), "should stop after passing window on page 2")
	require.Len(t, result.Posts, 4)

	// Sorted chronologically by PublishedAt:
	// 1003 (repost, orig 12:19), 1005 (original, 21:13), 1004 (quote->repost, 21:50), 1002 (reply, 22:15)
	require.Equal(t, "1003", result.Posts[0].StatusID)
	require.Equal(t, "@theunipcs", result.Posts[0].Account)
	require.Equal(t, domain.ContentTypeRepost, result.Posts[0].ContentType)
	require.Equal(t, "转帖 @RaikageCrypt：older post reposted recently", result.Posts[0].OriginalText)
	require.Empty(t, result.Posts[0].SummaryZH)
	require.Contains(t, result.Posts[0].Uncertainties, "转帖时间无法确认（显示为原帖发布时间）")

	require.Equal(t, "1005", result.Posts[1].StatusID)
	require.Equal(t, domain.ContentTypeOriginal, result.Posts[1].ContentType)
	require.Equal(t, "original within window", result.Posts[1].OriginalText)

	require.Equal(t, "1004", result.Posts[2].StatusID)
	require.Equal(t, domain.ContentTypeRepost, result.Posts[2].ContentType)
	require.Equal(t, "quoting someone\n\n引用 @other：quoted body", result.Posts[2].OriginalText)

	require.Equal(t, "1002", result.Posts[3].StatusID)
	require.Equal(t, domain.ContentTypeReply, result.Posts[3].ContentType)
	require.Equal(t, "@GiggleAcademy interesting", result.Posts[3].OriginalText)
}

func TestSearchMarksPartialWhenOneAccountFails(t *testing.T) {
	t.Parallel()

	windowEnd := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	windowStart := windowEnd.Add(-2 * time.Hour)

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/2/profile/broken/statuses" {
				return jsonResponse(http.StatusNotFound, `{"code":404,"message":"User not found"}`), nil
			}
			return jsonResponse(http.StatusOK, `{
			  "code": 200,
			  "results": [{
			    "id": "2001",
			    "url": "https://x.com/lookonchain/status/2001",
			    "text": "whale alert",
			    "created_timestamp": 1797977707,
			    "author": {"screen_name": "lookonchain"}
			  }]
			}`), nil
		}),
	}

	client := NewWithHTTPClient(config.Config{
		FxTwitter: config.FxTwitter{
			BaseURL:      "https://fxtwitter.invalid",
			Timeout:      5 * time.Second,
			MaxPages:     1,
			RequestDelay: 0,
			UserAgent:    "x-monitor-test/1.0",
		},
	}, httpClient, zap.NewNop())
	client.retryBaseDelay = 0

	result, err := client.Search(context.Background(), ports.SearchRequest{
		Accounts:    []string{"@lookonchain", "@broken"},
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
	})

	require.NoError(t, err)
	require.True(t, result.Partial)
	require.Equal(t, []string{"@lookonchain"}, result.SucceededAccounts)
	require.Len(t, result.FailedAccounts, 1)
	require.Equal(t, "@broken", result.FailedAccounts[0].Account)
	require.Equal(t, "account_not_found", result.FailedAccounts[0].Code)
	require.False(t, result.FailedAccounts[0].Permanent)
	require.Len(t, result.Posts, 1)
	require.Equal(t, "2001", result.Posts[0].StatusID)
}

func TestSearchRetriesTransientNotFoundAndRecovers(t *testing.T) {
	t.Parallel()

	windowEnd := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	windowStart := windowEnd.Add(-2 * time.Hour)

	var attempts int32
	httpClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			if atomic.AddInt32(&attempts, 1) == 1 {
				return jsonResponse(http.StatusNotFound, `{"code":404}`), nil
			}
			return jsonResponse(http.StatusOK, `{
			  "code": 200,
			  "results": [{
			    "id": "4001",
			    "url": "https://x.com/theunipcs/status/4001",
			    "text": "recovered after transient 404",
			    "created_timestamp": 1797977707,
			    "author": {"screen_name": "theunipcs"}
			  }]
			}`), nil
		}),
	}

	client := NewWithHTTPClient(config.Config{
		FxTwitter: config.FxTwitter{
			BaseURL:   "https://fxtwitter.invalid",
			Timeout:   5 * time.Second,
			MaxPages:  1,
			UserAgent: "x-monitor-test/1.0",
		},
	}, httpClient, zap.NewNop())
	client.retryBaseDelay = 0

	result, err := client.Search(context.Background(), ports.SearchRequest{
		Accounts:    []string{"@theunipcs"},
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
	})

	require.NoError(t, err)
	require.False(t, result.Partial)
	require.Equal(t, int32(2), atomic.LoadInt32(&attempts))
	require.Len(t, result.Posts, 1)
	require.Equal(t, "4001", result.Posts[0].StatusID)
}

func TestSearchRespectsPerAccountWindowStart(t *testing.T) {
	t.Parallel()

	windowEnd := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/2/profile/healthy/statuses":
				// Post is 5h before windowEnd: outside healthy's 2h window.
				return jsonResponse(http.StatusOK, `{
				  "code": 200,
				  "results": [{
				    "id": "3001",
				    "url": "https://x.com/healthy/status/3001",
				    "text": "too old for healthy",
				    "created_timestamp": 1797962400,
				    "author": {"screen_name": "healthy"}
				  }]
				}`), nil
			case "/2/profile/recovering/statuses":
				// Same timestamp (5h before windowEnd): inside recovering's 10h window.
				return jsonResponse(http.StatusOK, `{
				  "code": 200,
				  "results": [{
				    "id": "3002",
				    "url": "https://x.com/recovering/status/3002",
				    "text": "recovered post",
				    "created_timestamp": 1797962400,
				    "author": {"screen_name": "recovering"}
				  }]
				}`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{"code":404}`), nil
			}
		}),
	}

	client := NewWithHTTPClient(config.Config{
		FxTwitter: config.FxTwitter{
			BaseURL:   "https://fxtwitter.invalid",
			Timeout:   5 * time.Second,
			MaxPages:  1,
			UserAgent: "x-monitor-test/1.0",
		},
	}, httpClient, zap.NewNop())

	result, err := client.Search(context.Background(), ports.SearchRequest{
		Accounts:    []string{"@healthy", "@recovering"},
		WindowStart: windowEnd.Add(-10 * time.Hour),
		WindowEnd:   windowEnd,
		AccountWindowStart: map[string]time.Time{
			"@healthy":    windowEnd.Add(-2 * time.Hour),
			"@recovering": windowEnd.Add(-10 * time.Hour),
		},
	})

	require.NoError(t, err)
	require.False(t, result.Partial)
	require.Len(t, result.Posts, 1)
	require.Equal(t, "3002", result.Posts[0].StatusID)
	require.Equal(t, "@recovering", result.Posts[0].Account)
}

func TestSearchFailsWhenAllAccountsFail(t *testing.T) {
	t.Parallel()

	httpClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusNotFound, `{"code":404,"message":"Not found"}`), nil
		}),
	}

	client := NewWithHTTPClient(config.Config{
		FxTwitter: config.FxTwitter{
			BaseURL:   "https://fxtwitter.invalid",
			Timeout:   5 * time.Second,
			MaxPages:  1,
			UserAgent: "x-monitor-test/1.0",
		},
	}, httpClient, zap.NewNop())
	client.retryBaseDelay = 0

	_, err := client.Search(context.Background(), ports.SearchRequest{
		Accounts:    []string{"@missing"},
		WindowStart: time.Now().Add(-time.Hour),
		WindowEnd:   time.Now(),
	})

	var searchErr *domain.SearchError
	require.ErrorAs(t, err, &searchErr)
	require.Equal(t, "fxtwitter_request_failed", searchErr.Code)
}

func TestCheckVerifiesProfileEndpoint(t *testing.T) {
	t.Parallel()

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, "/2/profile/lookonchain", r.URL.Path)
			return jsonResponse(http.StatusOK, `{"code":200,"message":"OK"}`), nil
		}),
	}

	client := NewWithHTTPClient(config.Config{
		Monitor: config.Monitor{Accounts: []string{"@lookonchain"}},
		FxTwitter: config.FxTwitter{
			BaseURL:   "https://fxtwitter.invalid",
			Timeout:   5 * time.Second,
			UserAgent: "x-monitor-test/1.0",
		},
	}, httpClient, zap.NewNop())

	require.NoError(t, client.Check(context.Background()))
}
