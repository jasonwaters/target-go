package target

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultBaseURL is the host target.com's order pages call.
	DefaultBaseURL = "https://api.target.com"
	// DefaultAPIKey is the public key target.com's web pages send as x-api-key (seen in 2026). A
	// saved session carries the key the browser actually used, which takes precedence.
	DefaultAPIKey = "ff457966e64d5e877fdbad070f276d18ecec4a01"
	// DefaultUserAgent is used only when the saved session has no user-agent header.
	DefaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36"

	maxResponseBytes = 16 << 20
)

// Callers may match on these errors' messages (itemize's daily job greps for the first two to send
// alerts), so keep them stable.
var (
	// ErrNotAuthenticated means Target rejected the saved login, or there is none.
	ErrNotAuthenticated = errors.New("target auth check failed")
	// ErrBlocked means Target's bot protection (PerimeterX/HUMAN) answered instead of the API, or
	// it rate-limited the client (HTTP 429).
	ErrBlocked = errors.New("target blocked the request (bot protection)")
	// ErrNotFound means Target answered 404.
	ErrNotFound = errors.New("target: not found")
)

// IsFatal reports whether err stops every request, not just the one that got it: Target rejected
// the login or its bot protection answered, or the context ended. Callers reading several orders
// stop at such an error and carry on past any other.
func IsFatal(err error) bool {
	return errors.Is(err, ErrNotAuthenticated) || errors.Is(err, ErrBlocked) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Session is a signed-in target.com browser session: its cookies, the x-api-key the page used and
// the browser's other request headers (user-agent etc.), so requests look like that browser's.
type Session struct {
	Cookie  string            `json:"cookie"`
	APIKey  string            `json:"api_key,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	SavedAt time.Time         `json:"saved_at"`
	// SourceURL is the request the session was copied from (a known-good URL to test it with).
	SourceURL string `json:"source_url,omitempty"`
	// RefreshedAt is when Refresh last renewed the login.
	RefreshedAt time.Time `json:"refreshed_at,omitempty"`
}

// Client calls Target's order APIs with a saved Session. Requests are spaced out (3 s plus up to 2 s
// of random jitter by default) because Target's bot protection challenges clients that make quick
// bursts. Requests may be made from several goroutines (they are paced one at a time), but not
// while Refresh or EnsureFresh runs.
type Client struct {
	http        *http.Client
	baseURL     string
	refreshURL  string
	session     *Session
	sessionPath string
	minInterval time.Duration
	jitter      time.Duration
	dumpDir     string
	logger      *slog.Logger

	mu   sync.Mutex
	last time.Time
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL points the client at another host (tests).
func WithBaseURL(u string) ClientOption {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithPacing sets the minimum gap between requests and the extra random jitter added to it.
func WithPacing(minInterval, jitter time.Duration) ClientOption {
	return func(c *Client) { c.minInterval, c.jitter = minInterval, jitter }
}

// WithDumpDir saves every response body under dir (for building test fixtures from real data).
// The files hold order details, so they're written 0600.
func WithDumpDir(dir string) ClientOption { return func(c *Client) { c.dumpDir = dir } }

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) ClientOption { return func(c *Client) { c.logger = l } }

// WithHTTPClient replaces the HTTP client.
func WithHTTPClient(h *http.Client) ClientOption { return func(c *Client) { c.http = h } }

// NewClient creates a client for the given session.
func NewClient(session *Session, opts ...ClientOption) *Client {
	c := &Client{
		http:        &http.Client{Timeout: 30 * time.Second},
		baseURL:     DefaultBaseURL,
		refreshURL:  DefaultRefreshURL,
		session:     session,
		minInterval: 3 * time.Second,
		jitter:      2 * time.Second,
		logger:      slog.Default(),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Purchase types accepted by OrderHistory.
const (
	PurchaseOnline = "ONLINE"
	PurchaseStore  = "STORE"
)

// OrderHistory returns one page (1-based) of online or in-store order summaries, newest first.
func (c *Client) OrderHistory(ctx context.Context, purchaseType string, page, pageSize int) (*OrderHistoryResponse, error) {
	if purchaseType != PurchaseOnline && purchaseType != PurchaseStore {
		return nil, fmt.Errorf("target: invalid purchase type %q", purchaseType)
	}
	// As target.com/orders called them on 2026-10-09: online orders moved to post_orders, while the
	// in-store tab still uses guest_order_aggregations.
	path := "/post_orders/v1/orders/history"
	q := url.Values{}
	q.Set("page_number", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))
	q.Set("order_purchase_type", purchaseType)
	if purchaseType == PurchaseStore {
		path = "/guest_order_aggregations/v1/order_history"
		q.Set("pending_order", "true")
		q.Set("shipt_status", "true")
	}
	var out OrderHistoryResponse
	if err := c.get(ctx, path, q, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// OnlineOrder returns the details of an online order.
func (c *Client) OnlineOrder(ctx context.Context, orderNumber string) (*OnlineOrder, error) {
	if !validID.MatchString(orderNumber) {
		return nil, fmt.Errorf("target: invalid order number %q", orderNumber)
	}
	var out OnlineOrder
	if err := c.get(ctx, "/post_orders/v1/"+orderNumber, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// StoreOrder returns the details of an in-store receipt.
func (c *Client) StoreOrder(ctx context.Context, receiptID string) (*StoreOrder, error) {
	if !validID.MatchString(receiptID) {
		return nil, fmt.Errorf("target: invalid receipt id %q", receiptID)
	}
	q := url.Values{}
	q.Set("subscription", "false")
	var out StoreOrder
	if err := c.get(ctx, "/guest_order_aggregations/v1/"+receiptID+"/store_order_details", q, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Invoices lists the invoices of an online order: one per charge, plus any refunds. An order not
// charged yet has none (Target may answer 404 for it, as for an unknown order).
func (c *Client) Invoices(ctx context.Context, orderNumber string) (*InvoiceList, error) {
	if !validID.MatchString(orderNumber) {
		return nil, fmt.Errorf("target: invalid order number %q", orderNumber)
	}
	var out InvoiceList
	err := c.get(ctx, "/post_order_invoices/v1/orders/"+orderNumber+"/invoices", nil, &out)
	if errors.Is(err, ErrNotFound) {
		return &InvoiceList{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Invoice returns the lines and payments of one invoice of an online order.
func (c *Client) Invoice(ctx context.Context, orderNumber, invoiceID string) (*Invoice, error) {
	if !validID.MatchString(orderNumber) || !validID.MatchString(invoiceID) {
		return nil, fmt.Errorf("target: invalid invoice %q of order %q", invoiceID, orderNumber)
	}
	var out Invoice
	if err := c.get(ctx, "/post_order_invoices/v1/orders/"+orderNumber+"/invoices/"+invoiceID, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Check replays a GET of rawURL (a target.com URL, normally the session's SourceURL) and returns
// nil if Target answered it. It reports ErrNotAuthenticated or ErrBlocked like the other calls.
func (c *Client) Check(ctx context.Context, rawURL string) error {
	_, err := c.Get(ctx, rawURL)
	return err
}

// Verify tests the session before it is saved: it replays the request the session was copied from
// (SourceURL), which target.com itself just made, or else reads the first page of online orders.
func (c *Client) Verify(ctx context.Context) error {
	if c.session != nil && c.session.SourceURL != "" {
		return c.Check(ctx, c.session.SourceURL)
	}
	_, err := c.OrderHistory(ctx, PurchaseOnline, 1, 10)
	return err
}

// Get fetches any JSON API on Target's API host with the session and returns the body as Target
// sent it. target is a path with an optional query ("/post_orders/v1/912000000000001") or a whole
// https URL on target.com. Errors are reported like the other calls'.
func (c *Client) Get(ctx context.Context, target string) (json.RawMessage, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("target: bad URL %q: %w", target, err)
	}
	onTarget := u.Scheme == "https" && u.User == nil && isTargetHost(u.Hostname())
	var full string
	switch {
	case onTarget && c.baseURL == DefaultBaseURL:
		full = u.String()
	case onTarget, u.Scheme == "" && u.Host == "" && strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//"):
		if strings.Contains(u.Path, "..") {
			return nil, fmt.Errorf("target: bad path %q", target)
		}
		full = c.baseURL + u.RequestURI()
	default:
		return nil, fmt.Errorf("target: not a target.com URL: %q", target)
	}
	var out json.RawMessage
	if err := c.do(ctx, full, u.Path, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// isTargetHost reports whether host is target.com or one of its subdomains.
func isTargetHost(host string) bool {
	return host == "target.com" || strings.HasSuffix(host, ".target.com")
}

// Online order numbers are digits; receipt ids are digit groups joined by dashes.
var validID = regexp.MustCompile(`^[0-9][0-9-]{3,40}$`)

func (c *Client) get(ctx context.Context, path string, query url.Values, out any) error {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return c.do(ctx, u, path, out)
}

func (c *Client) do(ctx context.Context, u, path string, out any) error {
	if c.session == nil || c.session.Cookie == "" {
		return fmt.Errorf("%w: no saved Target session", ErrNotAuthenticated)
	}
	if err := c.pace(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	c.setHeaders(req)

	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("target: GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("target: reading %s: %w", path, err)
	}
	c.logger.Debug("target request", "path", path, "status", resp.StatusCode, "bytes", len(body), "duration", time.Since(started))
	c.dump(path, body)

	if err := classify(resp.StatusCode, resp.Header.Get("Content-Type"), body, path); err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("target: decoding %s: %w", path, err)
	}
	return nil
}

func (c *Client) setHeaders(req *http.Request) {
	for k, v := range c.session.Headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", DefaultUserAgent)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	if req.Header.Get("Origin") == "" {
		req.Header.Set("Origin", "https://www.target.com")
	}
	if req.Header.Get("Referer") == "" {
		req.Header.Set("Referer", "https://www.target.com/orders")
	}
	key := c.session.APIKey
	if key == "" {
		key = DefaultAPIKey
	}
	req.Header.Set("X-Api-Key", key)
	req.Header.Set("Cookie", c.session.Cookie)
}

// pace waits until minInterval (+ jitter) has passed since the previous request.
func (c *Client) pace(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.last.IsZero() {
		gap := c.minInterval
		if c.jitter > 0 {
			gap += rand.N(c.jitter)
		}
		if err := sleep(ctx, gap-time.Since(c.last)); err != nil {
			return err
		}
	}
	c.last = time.Now()
	return nil
}

// sleep waits for d (if positive), or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) dump(path string, body []byte) {
	if c.dumpDir == "" {
		return
	}
	name := time.Now().Format("20060102-150405.000") + strings.ReplaceAll(path, "/", "_") + ".json"
	if err := os.MkdirAll(c.dumpDir, 0o700); err == nil {
		err = os.WriteFile(filepath.Join(c.dumpDir, name), body, 0o600)
		if err == nil {
			return
		}
	}
	c.logger.Warn("could not save Target response", "dir", c.dumpDir)
}

// classify turns a non-API answer into ErrBlocked or ErrNotAuthenticated.
func classify(status int, contentType string, body []byte, path string) error {
	if isChallenge(contentType, body) {
		return fmt.Errorf("%w (HTTP %d on %s)", ErrBlocked, status, path)
	}
	if status >= 200 && status <= 299 {
		return nil
	}
	trimmed := bytes.TrimSpace(body)
	snippet := string(trimmed[:min(len(trimmed), 200)])
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%w (HTTP %d on %s): %s", ErrNotAuthenticated, status, path, snippet)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("%w (HTTP 429 on %s)", ErrBlocked, path)
	case status == http.StatusNotFound:
		return fmt.Errorf("%w (HTTP 404 on %s): %s", ErrNotFound, path, snippet)
	default:
		return fmt.Errorf("target: HTTP %d on %s: %s", status, path, snippet)
	}
}

// challengeMarkers appear only on PerimeterX's challenge page. An API answer (JSON) also counts as
// a challenge if it names PerimeterX at all; ordinary target.com pages embed its script.
var (
	challengeMarkers    = []string{"px-captcha", "press & hold"}
	apiChallengeMarkers = append(slices.Clip(challengeMarkers), "perimeterx", "_pxappid")
)

func isChallenge(contentType string, body []byte) bool {
	return strings.Contains(strings.ToLower(contentType), "text/html") || containsAny(body, 64<<10, apiChallengeMarkers)
}

// containsAny reports whether the first limit bytes of body contain any of markers, ignoring case.
func containsAny(body []byte, limit int, markers []string) bool {
	lower := bytes.ToLower(body[:min(len(body), limit)])
	for _, marker := range markers {
		if bytes.Contains(lower, []byte(marker)) {
			return true
		}
	}
	return false
}
