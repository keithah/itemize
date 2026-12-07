// Package bestbuy implements providers.OrderProvider for Best Buy purchases.
// Best Buy refuses requests from outside a browser, so the provider makes its
// requests from a page in an installed browser (see package browser).
package bestbuy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/adapters/providers/bestbuy/browser"
)

const (
	graphQLPath       = "/gateway/graphql"
	onlineOrderPath   = "/profile/ss/api/v1/orders/"
	storePurchasePath = "/purchasehistory/purchase-details"

	defaultRateLimit = time.Second
	// pageSize is what Best Buy's own page requests. maxPages bounds a year.
	pageSize = 10
	maxPages = 100
	// invoiceLag is how many days older than the window an online order may be.
	// It is charged when it ships, which takes weeks for a preorder.
	invoiceLag = 60
)

// Failures that affect every request. Their texts are fixed, so that no
// response content reaches logs or telemetry.
var (
	errBlocked     = errors.New("best buy refused the request; wait, then open bestbuy.com in a browser to see whether it asks for a check")
	errRateLimited = errors.New("best buy rate-limited the request; wait, or raise providers.bestbuy.rate_limit")
	errServer      = errors.New("best buy had a server error; try again later")
	errUnexpected  = errors.New("best buy returned data that itemize cannot read; the site probably changed")
	errNotFound    = errors.New("best buy has no such order")
)

// Page makes requests from a signed-in Best Buy page.
type Page interface {
	Fetch(ctx context.Context, req browser.Request) (*browser.Response, error)
	Close() error
}

// OpenFunc opens the browser. It is called once per sync, not at construction.
type OpenFunc func(ctx context.Context) (Page, error)

// Provider is the Best Buy OrderProvider.
type Provider struct {
	open      OpenFunc
	logger    *slog.Logger
	rateLimit time.Duration
	sleep     func(ctx context.Context, d time.Duration) error
}

var _ providers.OrderProvider = (*Provider)(nil)

// NewProvider returns a provider. rateLimit is the pause between requests; zero
// or less means one second.
func NewProvider(open OpenFunc, logger *slog.Logger, rateLimit time.Duration) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	if rateLimit <= 0 {
		rateLimit = defaultRateLimit
	}
	return &Provider{open: open, logger: logger, rateLimit: rateLimit, sleep: sleepContext}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Name returns the provider key.
func (p *Provider) Name() string { return "bestbuy" }

// DisplayName is also matched, ignoring case, against Monarch merchant names.
func (p *Provider) DisplayName() string { return "Best Buy" }

// SupportsDeliveryTips returns false.
func (p *Provider) SupportsDeliveryTips() bool { return false }

// SupportsRefunds returns false: returns are skipped.
func (p *Provider) SupportsRefunds() bool { return false }

// SupportsBulkFetch returns true.
func (p *Provider) SupportsBulkFetch() bool { return true }

// GetRateLimit returns the pause between requests.
func (p *Provider) GetRateLimit() time.Duration { return p.rateLimit }

// listEntry is one purchase in the purchase history.
type listEntry struct {
	ID      string    `json:"id"`
	Type    string    `json:"orderType"` // "online" or "store"
	Created time.Time `json:"created"`
	Total   float64   `json:"orderTotal"` // negative for a return
}

// FetchOrders returns the purchases charged in the window, latest charge first. A
// purchase that cannot be synced is skipped. Failures that affect every request
// stop the fetch, and so does a window in which nothing could be read.
func (p *Provider) FetchOrders(ctx context.Context, opts providers.FetchOptions) (_ []providers.Order, err error) {
	page, err := p.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to open best buy: %w", err)
	}
	defer p.closePage(page)

	first, last := calendarDay(opts.StartDate), calendarDay(opts.EndDate)
	entries, err := p.list(ctx, page, first.AddDate(0, 0, -invoiceLag), last)
	if err != nil {
		return nil, fmt.Errorf("failed to list best buy orders: %w", err)
	}

	var orders []providers.Order
	understood, unreadable := 0, 0
	var oldest time.Time // charge among orders
	for _, entry := range entries {
		// A store purchase is charged at once, on the UTC day or the day before. An
		// online order can have been charged later than all that came before it.
		if opts.MaxOrders > 0 && len(orders) >= opts.MaxOrders && entry.Type == "store" &&
			!calendarDay(entry.Created.UTC()).After(oldest) {
			continue
		}
		if cents(entry.Total) <= 0 {
			p.logger.Debug("skipping best buy return or uncharged order", "order_id", entry.ID)
			continue
		}
		// A day of slack covers the store's time zone.
		if entry.Type == "store" && entry.Created.Before(first.AddDate(0, 0, -1)) {
			continue
		}
		if err := p.sleep(ctx, p.rateLimit); err != nil {
			return nil, fmt.Errorf("best buy fetch stopped: %w", err)
		}
		order, err := p.fetchOrder(ctx, page, entry.ID, entry.Type == "store")
		var skip *skipError
		switch {
		case errors.As(err, &skip):
			understood++
			p.logSkip(entry.ID, skip)
			continue
		case err != nil && isOrderFailure(err):
			if errors.Is(err, errAmounts) {
				understood++
			} else {
				unreadable++
			}
			p.logger.Warn("skipping best buy order", "order_id", entry.ID, "reason", err.Error())
			continue
		case err != nil:
			return nil, fmt.Errorf("failed to fetch best buy order: %w", err)
		}
		understood++
		if order.date.Before(first) || order.date.After(last) {
			p.logger.Debug("skipping best buy order charged outside the window", "order_id", order.id)
			continue
		}
		if len(orders) == 0 || order.date.Before(oldest) {
			oldest = order.date
		}
		orders = append(orders, order)
	}
	if understood == 0 && unreadable > 0 {
		return nil, fmt.Errorf("could not read any best buy order (%d skipped)", unreadable)
	}
	sort.SliceStable(orders, func(i, j int) bool { return orders[i].GetDate().After(orders[j].GetDate()) })
	if opts.MaxOrders > 0 && len(orders) > opts.MaxOrders {
		orders = orders[:opts.MaxOrders]
	}
	p.logger.Info("fetched orders", "total", len(orders))
	return orders, nil
}

func (p *Provider) logSkip(id string, skip *skipError) {
	level := slog.LevelWarn
	if skip == errNotCharged || skip == errReturn || skip == errGiftCard {
		level = slog.LevelDebug // nothing for the user to do
	}
	p.logger.Log(context.Background(), level, "skipping best buy order", "order_id", id, "reason", skip.reason)
}

// isOrderFailure reports whether err concerns one order only.
func isOrderFailure(err error) bool {
	return errors.Is(err, errUnexpected) || errors.Is(err, errAmounts) || errors.Is(err, errNotFound)
}

// GetOrderDetails supports -order-id.
func (p *Provider) GetOrderDetails(ctx context.Context, orderID string) (providers.Order, error) {
	id, store := orderID, false
	if rest, ok := strings.CutPrefix(orderID, storeIDPrefix); ok {
		id, store = strings.ReplaceAll(rest, "-", " "), true
	}
	if !validID(id, store) {
		return nil, fmt.Errorf("%q is not a best buy order ID; use one such as BBY01-000000000000 or %s1-2-3-010126", orderID, storeIDPrefix)
	}
	page, err := p.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to open best buy: %w", err)
	}
	defer p.closePage(page)
	order, err := p.fetchOrder(ctx, page, id, store)
	if err != nil {
		return nil, fmt.Errorf("cannot sync best buy order: %w", err)
	}
	return order, nil
}

// HealthCheck opens the browser and lists one purchase.
func (p *Provider) HealthCheck(ctx context.Context) error {
	page, err := p.open(ctx)
	if err == nil {
		defer p.closePage(page)
		err = Verify(ctx, page)
	}
	if err != nil {
		return fmt.Errorf("best buy health check failed: %w", err)
	}
	return nil
}

func (p *Provider) closePage(page Page) {
	if err := page.Close(); err != nil {
		p.logger.Warn("best buy browser did not close cleanly", "error", err.Error())
	}
}

// Verify reports whether Best Buy accepts the page's sign-in.
func Verify(ctx context.Context, page Page) error {
	_, _, err := listPage(ctx, page, time.Now().Year(), 0, 1)
	return err
}

func validID(id string, store bool) bool {
	if store {
		return storeKeyPattern.MatchString(id)
	}
	return onlineIDPattern.MatchString(id)
}

func (p *Provider) fetchOrder(ctx context.Context, page Page, id string, store bool) (*Order, error) {
	if !validID(id, store) {
		return nil, errUnexpected
	}
	path := onlineOrderPath + id
	if store {
		path = storePurchasePath + "?" + url.Values{"purchaseKey": {id}}.Encode()
	}
	body, err := fetch(ctx, page, browser.Request{Path: path})
	if err != nil {
		return nil, err
	}
	if store {
		return parseStorePurchase(id, body)
	}
	return parseOnlineOrder(id, body)
}

// list returns the purchases created from first to last, newest first. Best Buy
// filters by year and does not sort within it, so whole years are read.
func (p *Provider) list(ctx context.Context, page Page, first, last time.Time) ([]listEntry, error) {
	// Creation times are in UTC, so the last local day can end on the next day.
	end := last.AddDate(0, 0, 2)
	seen := map[string]bool{}
	var kept []listEntry
	for year := first.Year(); year <= last.Year(); year++ {
		for n := 0; ; n++ {
			if n == maxPages {
				return nil, errUnexpected
			}
			if err := p.sleep(ctx, p.rateLimit); err != nil {
				return nil, err
			}
			entries, more, err := listPage(ctx, page, year, n*pageSize, pageSize)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				if entry.ID == "" || entry.Created.IsZero() {
					return nil, errUnexpected
				}
				if !seen[entry.ID] && !entry.Created.Before(first) && entry.Created.Before(end) {
					seen[entry.ID] = true
					kept = append(kept, entry)
				}
			}
			if !more {
				break
			}
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Created.After(kept[j].Created) })
	return kept, nil
}

const listQuery = `query PurchaseList($offset: Int, $limit: Int, $year: Int) {
  customer { purchaseHistoryOrdersExperience {
    closedOrdersAndTransactions(pagination: {limit: $limit, offset: $offset}, filter: {excludeZeroDollarPosLog: true, transactionYear: $year}) {
      entries { id orderType created orderTotal } pageInfo { hasNext }
    }
    openOrders(pagination: {limit: $limit, offset: $offset}, filter: {includeCanceledOrders: false, includeCompletedOrders: false, transactionYear: $year}) {
      entries { id orderType created orderTotal } pageInfo { hasNext }
    }
  } }
}`

func listPage(ctx context.Context, page Page, year, offset, limit int) ([]listEntry, bool, error) {
	query, err := json.Marshal(map[string]any{
		"operationName": "PurchaseList",
		"query":         listQuery,
		"variables":     map[string]int{"offset": offset, "limit": limit, "year": year},
	})
	if err != nil {
		return nil, false, fmt.Errorf("encode best buy query: %w", err)
	}
	body, err := fetch(ctx, page, browser.Request{Path: graphQLPath, Body: string(query)})
	if err != nil {
		return nil, false, err
	}
	type list struct {
		Entries  []listEntry `json:"entries"`
		PageInfo struct {
			HasNext bool `json:"hasNext"`
		} `json:"pageInfo"`
	}
	var data struct {
		Data struct {
			Customer struct {
				History struct {
					Closed *list `json:"closedOrdersAndTransactions"`
					Open   *list `json:"openOrders"`
				} `json:"purchaseHistoryOrdersExperience"`
			} `json:"customer"`
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	if browser.GraphQLRefused(body) {
		return nil, false, browser.ErrSignedOut
	}
	if json.Unmarshal([]byte(body), &data) != nil {
		return nil, false, errUnexpected
	}
	closed, open := data.Data.Customer.History.Closed, data.Data.Customer.History.Open
	if len(data.Errors) > 0 || closed == nil || open == nil {
		return nil, false, errUnexpected
	}
	return append(closed.Entries, open.Entries...), closed.PageInfo.HasNext || open.PageInfo.HasNext, nil
}

// fetch returns the body of a successful response.
func fetch(ctx context.Context, page Page, req browser.Request) (string, error) {
	resp, err := page.Fetch(ctx, req)
	if err != nil {
		return "", err
	}
	switch {
	case resp.Status == 401 || strings.HasPrefix(resp.Path, "/identity/"):
		return "", browser.ErrSignedOut
	case resp.Status == 403:
		return "", errBlocked
	case resp.Status == 404:
		return "", errNotFound
	case resp.Status == 429:
		return "", errRateLimited
	case resp.Status >= 500:
		return "", errServer
	case resp.Status != 200:
		return "", errUnexpected
	}
	return resp.Body, nil
}
