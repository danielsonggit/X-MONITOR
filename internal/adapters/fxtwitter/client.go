package fxtwitter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sudoHG/x-monitor/internal/domain"
	"github.com/sudoHG/x-monitor/internal/infrastructure/config"
	"github.com/sudoHG/x-monitor/internal/ports"
	"go.uber.org/zap"
)

const (
	maxResponseBytes   = 16 << 20
	maxRequestAttempts = 3
	repostLookbackCap  = 24 * time.Hour
)

type Client struct {
	cfg            config.Config
	httpClient     *http.Client
	logger         *zap.Logger
	retryBaseDelay time.Duration
}

type statusesResponse struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Results []json.RawMessage `json:"results"`
	Cursor  *cursorObject     `json:"cursor"`
}

type profileResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type cursorObject struct {
	Top    string `json:"top"`
	Bottom string `json:"bottom"`
}

type statusItem struct {
	Type             string       `json:"type"`
	URL              string       `json:"url"`
	ID               string       `json:"id"`
	Text             string       `json:"text"`
	CreatedAt        string       `json:"created_at"`
	CreatedTimestamp int64        `json:"created_timestamp"`
	Author           *profileRef  `json:"author"`
	ReplyingTo       *replyTarget `json:"replying_to"`
	Quote            *quotedPost  `json:"quote"`
	RepostedBy       *profileRef  `json:"reposted_by"`
	Media            *mediaObject `json:"media"`
	Pinned           bool         `json:"pinned"`
}

type profileRef struct {
	ScreenName string `json:"screen_name"`
	Name       string `json:"name"`
}

type replyTarget struct {
	ScreenName string `json:"screen_name"`
	Status     string `json:"status"`
	URL        string `json:"url"`
}

type quotedPost struct {
	URL    string      `json:"url"`
	ID     string      `json:"id"`
	Text   string      `json:"text"`
	Author *profileRef `json:"author"`
}

type mediaObject struct {
	All []json.RawMessage `json:"all"`
}

type apiError struct {
	statusCode int
	apiCode    int
	message    string
	retryAfter time.Duration
	retryable  bool
}

func (e *apiError) Error() string {
	if e.message != "" {
		return fmt.Sprintf("fxtwitter status %d (code %d): %s", e.statusCode, e.apiCode, e.message)
	}
	return fmt.Sprintf("fxtwitter status %d (code %d)", e.statusCode, e.apiCode)
}

func New(cfg config.Config, logger *zap.Logger) (*Client, error) {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default HTTP transport has unexpected type")
	}
	httpClient := &http.Client{
		Transport: transport.Clone(),
		Timeout:   cfg.FxTwitter.Timeout,
	}
	return NewWithHTTPClient(cfg, httpClient, logger), nil
}

func NewWithHTTPClient(cfg config.Config, httpClient *http.Client, logger *zap.Logger) *Client {
	return &Client{
		cfg:            cfg,
		httpClient:     httpClient,
		logger:         logger.Named("fxtwitter"),
		retryBaseDelay: time.Second,
	}
}

func (c *Client) Check(ctx context.Context) error {
	handle := "X"
	if len(c.cfg.Monitor.Accounts) > 0 {
		handle = strings.TrimPrefix(domain.NormalizeAccount(c.cfg.Monitor.Accounts[0]), "@")
	}
	endpoint := c.baseURL() + "/2/profile/" + url.PathEscape(handle)
	body, err := c.getJSON(ctx, endpoint)
	if err != nil {
		return &domain.SearchError{
			Code:    "fxtwitter_check_failed",
			Message: "FxTwitter API health check failed",
			Cause:   err,
		}
	}
	var payload profileResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return &domain.SearchError{
			Code:    "fxtwitter_invalid_response",
			Message: "FxTwitter profile check returned invalid JSON",
			Cause:   err,
		}
	}
	if payload.Code != http.StatusOK {
		return &domain.SearchError{
			Code:    "fxtwitter_check_failed",
			Message: fmt.Sprintf("FxTwitter profile check returned code %d: %s", payload.Code, payload.Message),
		}
	}
	return nil
}

func (c *Client) Search(ctx context.Context, request ports.SearchRequest) (ports.SearchResult, error) {
	if len(request.Accounts) == 0 {
		return ports.SearchResult{RunID: "fxtwitter-" + uuid.NewString()}, nil
	}
	allowedTypes := make(map[domain.ContentType]struct{}, len(request.ContentTypes))
	for _, contentType := range request.ContentTypes {
		allowedTypes[contentType] = struct{}{}
	}
	includeReplies := len(allowedTypes) == 0
	if _, ok := allowedTypes[domain.ContentTypeReply]; ok {
		includeReplies = true
	}

	seenURLs := make(map[string]struct{})
	seenIDs := make(map[string]struct{})
	posts := make([]domain.Post, 0)
	succeededAccounts := make([]string, 0, len(request.Accounts))
	failedAccounts := make([]ports.AccountFailure, 0)
	var firstErr error

	for index, rawAccount := range request.Accounts {
		if index > 0 {
			if err := sleepContext(ctx, c.cfg.FxTwitter.RequestDelay); err != nil {
				return ports.SearchResult{}, &domain.SearchError{
					Code:    "fxtwitter_cancelled",
					Message: "FxTwitter search cancelled",
					Cause:   err,
				}
			}
		}
		account := domain.NormalizeAccount(rawAccount)
		accountPosts, err := c.fetchAccountPosts(ctx, account, request, allowedTypes, includeReplies)
		if err != nil {
			failure := classifyAccountFailure(account, err)
			failedAccounts = append(failedAccounts, failure)
			if firstErr == nil {
				firstErr = fmt.Errorf("account %s: %w", account, err)
			}
			c.logger.Warn("failed to fetch FxTwitter timeline for account",
				zap.String("account", account),
				zap.String("error_code", failure.Code),
				zap.Bool("permanent", failure.Permanent),
				zap.Error(err),
			)
			continue
		}
		succeededAccounts = append(succeededAccounts, account)
		for _, post := range accountPosts {
			if _, exists := seenURLs[post.StatusURL]; exists {
				continue
			}
			if _, exists := seenIDs[post.StatusID]; exists {
				continue
			}
			seenURLs[post.StatusURL] = struct{}{}
			seenIDs[post.StatusID] = struct{}{}
			posts = append(posts, post)
		}
	}

	if len(failedAccounts) == len(request.Accounts) {
		return ports.SearchResult{}, &domain.SearchError{
			Code:    "fxtwitter_request_failed",
			Message: "FxTwitter failed for all monitored accounts",
			Cause:   firstErr,
		}
	}

	sortPosts(posts)
	return ports.SearchResult{
		RunID:             "fxtwitter-" + uuid.NewString(),
		Posts:             posts,
		Partial:           len(failedAccounts) > 0,
		SucceededAccounts: succeededAccounts,
		FailedAccounts:    failedAccounts,
	}, nil
}

func (c *Client) fetchAccountPosts(
	ctx context.Context,
	account string,
	request ports.SearchRequest,
	allowedTypes map[domain.ContentType]struct{},
	includeReplies bool,
) ([]domain.Post, error) {
	handle := strings.TrimPrefix(account, "@")
	maxPages := c.cfg.FxTwitter.MaxPages
	if maxPages < 1 {
		maxPages = 1
	}
	windowStart := request.WindowStart.UTC()
	if request.AccountWindowStart != nil {
		if perAccount, ok := request.AccountWindowStart[strings.ToLower(account)]; ok && !perAccount.IsZero() {
			windowStart = perAccount.UTC()
		}
	}
	windowEnd := request.WindowEnd.UTC()
	repostEarliest := windowStart.Add(-repostLookbackCap)

	var (
		cursor             string
		olderAuthoredCount int
		passedWindow       bool
		collected          []domain.Post
	)

	for page := 0; page < maxPages; page++ {
		if page > 0 {
			if err := sleepContext(ctx, c.cfg.FxTwitter.RequestDelay); err != nil {
				return nil, err
			}
		}
		endpoint := c.buildStatusesURL(handle, includeReplies, cursor)
		body, err := c.getJSON(ctx, endpoint)
		if err != nil {
			return nil, err
		}
		var doc statusesResponse
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, fmt.Errorf("decode FxTwitter statuses response: %w", err)
		}
		if doc.Code != http.StatusOK {
			return nil, &apiError{
				statusCode: http.StatusOK,
				apiCode:    doc.Code,
				message:    doc.Message,
			}
		}
		if len(doc.Results) == 0 {
			break
		}

		for _, raw := range doc.Results {
			var item statusItem
			if err := json.Unmarshal(raw, &item); err != nil {
				continue
			}
			isAuthor := item.Author != nil && domain.EqualAccount(account, "@"+item.Author.ScreenName)
			isReposter := item.RepostedBy != nil && domain.EqualAccount(account, "@"+item.RepostedBy.ScreenName)
			if !isAuthor && !isReposter {
				// with_replies=1 includes parent tweets from other users as conversation context.
				continue
			}

			publishedAt := parseTimestamp(item)
			contentType := classifyContentType(item, isReposter)

			var uncertainties []string
			if !isReposter {
				if publishedAt == nil {
					uncertainties = append(uncertainties, "发布时间无法确认")
				} else {
					if publishedAt.After(windowEnd) {
						continue
					}
					if publishedAt.Before(windowStart) {
						olderAuthoredCount++
						if !item.Pinned && olderAuthoredCount >= 2 {
							passedWindow = true
						}
						continue
					}
				}
			} else {
				if publishedAt == nil {
					uncertainties = append(uncertainties, "发布时间无法确认")
				} else {
					if publishedAt.After(windowEnd) {
						continue
					}
					if publishedAt.Before(windowStart) {
						if passedWindow || publishedAt.Before(repostEarliest) {
							continue
						}
						uncertainties = append(uncertainties, "转帖时间无法确认（显示为原帖发布时间）")
					}
				}
			}

			if len(allowedTypes) > 0 {
				if _, ok := allowedTypes[contentType]; !ok {
					continue
				}
			}

			rawURL := strings.TrimSpace(item.URL)
			if rawURL == "" && item.Author != nil && item.Author.ScreenName != "" && item.ID != "" {
				rawURL = "https://x.com/" + item.Author.ScreenName + "/status/" + item.ID
			}
			canonical, statusID, _, err := domain.CanonicalizeStatusURL(rawURL)
			if err != nil {
				continue
			}

			collected = append(collected, domain.Post{
				StatusURL:     canonical,
				StatusID:      statusID,
				Account:       account,
				ContentType:   contentType,
				PublishedAt:   publishedAt,
				OriginalText:  formatOriginalText(item, isReposter),
				Uncertainties: uncertainties,
				RawJSON:       strings.TrimSpace(string(raw)),
			})
		}

		if passedWindow || doc.Cursor == nil || doc.Cursor.Bottom == "" || doc.Cursor.Bottom == cursor {
			break
		}
		cursor = doc.Cursor.Bottom
	}

	return collected, nil
}

func (c *Client) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(c.cfg.FxTwitter.BaseURL), "/")
	if base == "" {
		return "https://api.fxtwitter.com"
	}
	return base
}

func (c *Client) userAgent() string {
	agent := strings.TrimSpace(c.cfg.FxTwitter.UserAgent)
	if agent == "" {
		return "x-monitor/1.0"
	}
	return agent
}

func (c *Client) buildStatusesURL(handle string, includeReplies bool, cursor string) string {
	query := url.Values{}
	if includeReplies {
		query.Set("with_replies", "1")
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	endpoint := c.baseURL() + "/2/profile/" + url.PathEscape(handle) + "/statuses"
	if encoded := query.Encode(); encoded != "" {
		return endpoint + "?" + encoded
	}
	return endpoint
}

func (c *Client) getJSON(ctx context.Context, endpoint string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < maxRequestAttempts; attempt++ {
		body, err := c.doGetJSON(ctx, endpoint)
		if err == nil {
			return body, nil
		}
		lastErr = err
		var apiErr *apiError
		retryable := true
		delay := time.Duration(attempt+1) * c.retryBaseDelay
		if errors.As(err, &apiErr) {
			retryable = apiErr.retryable
			if apiErr.retryAfter > delay {
				delay = apiErr.retryAfter
			}
		} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			retryable = false
		}
		if !retryable || attempt == maxRequestAttempts-1 {
			break
		}
		if sleepErr := sleepContext(ctx, delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
	return nil, lastErr
}

func (c *Client) doGetJSON(ctx context.Context, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build FxTwitter request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read FxTwitter response: %w", err)
	}

	var envelope struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &envelope)

	effectiveCode := resp.StatusCode
	if envelope.Code != 0 && envelope.Code != http.StatusOK {
		effectiveCode = envelope.Code
	}
	if resp.StatusCode != http.StatusOK || (envelope.Code != 0 && envelope.Code != http.StatusOK) {
		return nil, &apiError{
			statusCode: resp.StatusCode,
			apiCode:    envelope.Code,
			message:    strings.TrimSpace(envelope.Message),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			retryable:  effectiveCode == http.StatusNotFound || effectiveCode == http.StatusTooManyRequests || effectiveCode >= http.StatusInternalServerError,
		}
	}
	return body, nil
}

func parseRetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(header); err == nil {
		if delta := time.Until(when); delta > 0 {
			return delta
		}
	}
	return 0
}

func parseTimestamp(item statusItem) *time.Time {
	if item.CreatedTimestamp > 0 {
		ts := time.Unix(item.CreatedTimestamp, 0).UTC()
		return &ts
	}
	if raw := strings.TrimSpace(item.CreatedAt); raw != "" {
		for _, layout := range []string{time.RubyDate, time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, raw); err == nil {
				ts := parsed.UTC()
				return &ts
			}
		}
	}
	return nil
}

func classifyContentType(item statusItem, isReposter bool) domain.ContentType {
	if isReposter {
		return domain.ContentTypeRepost
	}
	if item.ReplyingTo != nil && (strings.TrimSpace(item.ReplyingTo.ScreenName) != "" || strings.TrimSpace(item.ReplyingTo.Status) != "") {
		return domain.ContentTypeReply
	}
	if item.Quote != nil {
		return domain.ContentTypeRepost
	}
	return domain.ContentTypeOriginal
}

func formatOriginalText(item statusItem, isReposter bool) string {
	text := strings.TrimSpace(item.Text)
	if text == "" && item.Media != nil && len(item.Media.All) > 0 {
		text = "[附带媒体]"
	}
	var parts []string
	if isReposter && item.Author != nil && strings.TrimSpace(item.Author.ScreenName) != "" {
		if text != "" {
			parts = append(parts, fmt.Sprintf("转帖 @%s：%s", item.Author.ScreenName, text))
		} else {
			parts = append(parts, fmt.Sprintf("转帖 @%s", item.Author.ScreenName))
		}
	} else if item.ReplyingTo != nil && strings.TrimSpace(item.ReplyingTo.ScreenName) != "" {
		prefix := "@" + item.ReplyingTo.ScreenName
		if text != "" && !strings.HasPrefix(strings.ToLower(text), strings.ToLower(prefix)) {
			parts = append(parts, fmt.Sprintf("回复 %s：%s", prefix, text))
		} else if text != "" {
			parts = append(parts, text)
		} else {
			parts = append(parts, fmt.Sprintf("回复 %s", prefix))
		}
	} else if text != "" {
		parts = append(parts, text)
	}

	if item.Quote != nil {
		quoteText := strings.TrimSpace(item.Quote.Text)
		quoteAuthor := ""
		if item.Quote.Author != nil && strings.TrimSpace(item.Quote.Author.ScreenName) != "" {
			quoteAuthor = "@" + item.Quote.Author.ScreenName
		}
		if quoteAuthor != "" && quoteText != "" {
			parts = append(parts, fmt.Sprintf("引用 %s：%s", quoteAuthor, quoteText))
		} else if quoteText != "" {
			parts = append(parts, fmt.Sprintf("引用：%s", quoteText))
		}
	}
	return strings.Join(parts, "\n\n")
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

func classifyAccountFailure(account string, err error) ports.AccountFailure {
	failure := ports.AccountFailure{
		Account: account,
		Code:    "upstream_error",
		Message: err.Error(),
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		effectiveCode := apiErr.statusCode
		if apiErr.apiCode != 0 && apiErr.apiCode != http.StatusOK {
			effectiveCode = apiErr.apiCode
		}
		switch effectiveCode {
		case http.StatusNotFound:
			// FxTwitter intermittently maps transient X upstream failures to 404,
			// so require consecutive run failures before alerting.
			failure.Code = "account_not_found"
			failure.Permanent = false
		case http.StatusBadRequest, http.StatusForbidden, http.StatusUnauthorized:
			failure.Code = "account_unavailable"
			failure.Permanent = true
		case http.StatusTooManyRequests:
			failure.Code = "rate_limited"
		default:
			failure.Code = "upstream_error"
		}
	}
	return failure
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var _ ports.Searcher = (*Client)(nil)
