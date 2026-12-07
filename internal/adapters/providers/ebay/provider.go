// Package ebay implements providers.OrderProvider for eBay purchases. It wraps
// github.com/keithah/ebay-go, which reads the signed-in buyer's purchase
// history with cookies saved from a browser.
package ebay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	ebaygo "github.com/keithah/ebay-go"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// ebayClient is the subset of ebay-go's *Client that the provider uses, so
// tests can replace it.
type ebayClient interface {
	ListRange(ctx context.Context, start, end time.Time) ([]ebaygo.OrderSummary, error)
	GetOrder(ctx context.Context, orderID string) (ebaygo.OrderDetail, error)
	HealthCheck(ctx context.Context) error
}

const (
	providerName = "ebay"
	// defaultRateLimit is the pause between order-detail requests when the
	// config sets none. eBay also caps detail pages per day.
	defaultRateLimit = 2 * time.Second
	// maxDetailAttempts bounds retries of a rate-limited detail request.
	maxDetailAttempts = 3
	// maxUnreadableInRow is how many unreadable orders in a row mean that eBay
	// blocks the session or changed its pages.
	maxUnreadableInRow = 3
)

var (
	errNoClient = errors.New("ebay client not initialized")

	// orderIDPattern is the form that ebay-go accepts. Checking it here keeps a
	// malformed ID from looking like a failed request.
	orderIDPattern = regexp.MustCompile(`^\d+(?:-\d+)+$`)
)

// Provider is the eBay OrderProvider.
type Provider struct {
	client    ebayClient
	logger    *slog.Logger
	rateLimit time.Duration
	sleep     func(ctx context.Context, d time.Duration) error
}

// NewProvider constructs an eBay provider. rateLimit is the pause between
// order-detail requests; zero or negative uses the 2s default. Callers are
// responsible for scoping the logger (e.g. system="ebay").
func NewProvider(client *ebaygo.Client, logger *slog.Logger, rateLimit time.Duration) *Provider {
	if client == nil {
		// A nil *Client in the interface would not compare equal to nil.
		return newProvider(nil, logger, rateLimit)
	}
	return newProvider(client, logger, rateLimit)
}

func newProvider(client ebayClient, logger *slog.Logger, rateLimit time.Duration) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	if rateLimit <= 0 {
		rateLimit = defaultRateLimit
	}
	return &Provider{client: client, logger: logger, rateLimit: rateLimit, sleep: sleepContext}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Name is the CLI-facing identifier.
func (p *Provider) Name() string { return providerName }

// DisplayName is the human-readable identifier. The sync orchestrator also
// matches it, ignoring case, against Monarch merchant names.
func (p *Provider) DisplayName() string { return "eBay" }

// FetchOrders returns the orders placed from StartDate through EndDate with
// their details, which the purchase list does not have.
//
// Failures that affect every request (sign-in, bot check, daily limit,
// throttling that outlasts retries, network or server outage, cancellation)
// abort the fetch. An order that eBay cannot find or that cannot be read is
// skipped with a warning.
//
// FetchOrders still returns an error when such failures suggest that eBay
// blocks the session or changed its pages, so that this is not reported as
// success:
//   - Several orders in a row could not be read.
//   - The last order could not be read, and eBay then fails a health check.
//   - No order is usable and one could not be read.
//   - eBay could not find several orders that it lists, and no other order
//     could be read.
//
// Returned errors are sanitized (see SanitizeError).
func (p *Provider) FetchOrders(ctx context.Context, opts providers.FetchOptions) ([]providers.Order, error) {
	if p.client == nil {
		return nil, errNoClient
	}
	p.logger.Info("fetching orders",
		slog.Time("start_date", opts.StartDate),
		slog.Time("end_date", opts.EndDate),
		slog.Int("max_orders", opts.MaxOrders))

	summaries, err := p.client.ListRange(ctx, opts.StartDate, opts.EndDate)
	if err != nil {
		return nil, fmt.Errorf("failed to list ebay orders: %w", SanitizeError(err))
	}

	orders := make([]providers.Order, 0, len(summaries))
	seen := make(map[string]bool, len(summaries))
	var attempted, failed, unreadable, unreadableInRow, notFound int
	var lastFailure error
	addUnreadable := func(err error) {
		failed++
		unreadable++
		unreadableInRow++
		lastFailure = err
	}
	for _, summary := range summaries {
		if opts.MaxOrders > 0 && len(orders) >= opts.MaxOrders {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ebay order fetch interrupted: %w", SanitizeError(err))
		}
		if seen[summary.ID] || !inRange(summary.OrderDate, opts.StartDate, opts.EndDate) {
			continue
		}
		seen[summary.ID] = true
		// A list total of zero does not show that nothing was charged, so only
		// the status can rule an order out before its details are known.
		if isCanceledStatus(summary.Status) {
			p.logger.Debug("skipping canceled ebay order", slog.String("order_id", summary.ID))
			continue
		}

		if attempted > 0 {
			if err := p.sleep(ctx, p.rateLimit); err != nil {
				return nil, fmt.Errorf("ebay order fetch interrupted: %w", SanitizeError(err))
			}
		}
		attempted++

		order, err := p.loadOrder(ctx, summary.ID)
		var skip *skipError
		var ebayErr *Error
		switch {
		case err == nil:
			orders = append(orders, order)
			unreadableInRow = 0
		case errors.As(err, &skip):
			p.logger.Log(ctx, skip.level, "skipping ebay order",
				slog.String("order_id", summary.ID), slog.String("reason", skip.reason))
			if skip.unreadable {
				addUnreadable(err)
			} else {
				unreadableInRow = 0
			}
		case errors.As(err, &ebayErr) && ebayErr.isolated():
			p.logger.Warn("failed to fetch ebay order details, skipping",
				slog.String("order_id", summary.ID), slog.String("error", err.Error()))
			switch ebayErr.Kind {
			case ErrorKindNotFound:
				failed++
				notFound++
				lastFailure = err
			case ErrorKindUnsupported:
				failed++
				unreadableInRow = 0
			default:
				addUnreadable(err)
			}
		default:
			return nil, fmt.Errorf("failed to fetch ebay order details: %w", err)
		}
		if unreadableInRow >= maxUnreadableInRow {
			return nil, fmt.Errorf("could not read %d ebay orders in a row: %w", unreadableInRow, lastFailure)
		}
	}

	if len(orders) == 0 && (unreadable > 0 || (notFound > 1 && notFound == attempted)) {
		return nil, fmt.Errorf("failed to fetch any ebay order details (%d skipped): %w", failed, lastFailure)
	}
	// An order read after an unreadable one shows that eBay still answers. The
	// last order has none after it.
	if unreadableInRow > 0 {
		if err := p.sleep(ctx, p.rateLimit); err != nil {
			return nil, fmt.Errorf("ebay order fetch interrupted: %w", SanitizeError(err))
		}
		if err := p.HealthCheck(ctx); err != nil {
			return nil, err
		}
	}
	// Foreign orders claim their charges by order number. They go first, so that
	// a US order for the same amount cannot take one of those charges.
	slices.SortStableFunc(orders, func(a, b providers.Order) int {
		_, aForeign := providers.AsForeignOrder(a)
		_, bForeign := providers.AsForeignOrder(b)
		switch {
		case aForeign == bForeign:
			return 0
		case aForeign:
			return -1
		default:
			return 1
		}
	})
	p.logger.Info("fetched orders", slog.Int("total", len(orders)), slog.Int("failed", failed))
	return orders, nil
}

// GetOrderDetails loads one order by its eBay order number. An order that
// FetchOrders would skip is an error that names the reason.
func (p *Provider) GetOrderDetails(ctx context.Context, orderID string) (providers.Order, error) {
	if p.client == nil {
		return nil, errNoClient
	}
	order, err := p.loadOrder(ctx, orderID)
	if err != nil {
		return nil, fmt.Errorf("cannot use ebay order %q: %w", orderID, err)
	}
	return order, nil
}

// skipError explains why an order that was loaded cannot be synced.
type skipError struct {
	reason string
	level  slog.Level
	// unreadable marks a fault in the data rather than a property of the order.
	unreadable bool
}

func (e *skipError) Error() string { return e.reason }

// loadOrder fetches one order and checks that it can be synced. The error is
// either a *skipError or a sanitized *Error.
func (p *Provider) loadOrder(ctx context.Context, orderID string) (*Order, error) {
	if !orderIDPattern.MatchString(orderID) {
		return nil, &skipError{reason: "not an ebay order number (expected a form like 12-34567-89012)", level: slog.LevelWarn, unreadable: true}
	}
	detail, err := p.getOrderWithRetry(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if skip := checkOrder(detail); skip != nil {
		return nil, skip
	}
	return &Order{detail: detail}, nil
}

// checkOrder returns nil if the order has one charge that its items
// explain.
func checkOrder(d ebaygo.OrderDetail) *skipError {
	charged, refunded := toCents(d.Charged()), toCents(d.TotalRefunded)
	switch {
	case d.Canceled:
		return &skipError{reason: "the order was canceled", level: slog.LevelDebug}
	case d.Currency == "":
		return &skipError{reason: "the order's currency is unknown", level: slog.LevelWarn}
	case refunded > 0 && refunded >= charged-1:
		return &skipError{reason: "the order was fully refunded", level: slog.LevelDebug}
	case refunded > 0:
		return &skipError{reason: "the order was partially refunded, so it must be split by hand", level: slog.LevelWarn}
	case charged <= 0:
		return &skipError{reason: "nothing was charged for the order", level: slog.LevelDebug}
	case charged < int64(len(d.Items)):
		return &skipError{reason: "the order cost less than a cent per item, so it cannot be split", level: slog.LevelWarn}
	case len(d.Items) == 0:
		return &skipError{reason: "ebay returned no items for the order", level: slog.LevelWarn, unreadable: true}
	}
	return nil
}

// getOrderWithRetry fetches one order's details, retrying rate-limited
// requests with exponential backoff from the provider rate limit. The returned
// error is always sanitized.
func (p *Provider) getOrderWithRetry(ctx context.Context, orderID string) (ebaygo.OrderDetail, error) {
	backoff := p.rateLimit
	for attempt := 1; ; attempt++ {
		detail, err := p.client.GetOrder(ctx, orderID)
		if err == nil {
			return detail, nil
		}
		if !errors.Is(err, ebaygo.ErrRateLimited) || attempt >= maxDetailAttempts {
			return ebaygo.OrderDetail{}, SanitizeError(err)
		}
		backoff *= 2
		p.logger.Debug("ebay rate-limited order details, backing off",
			slog.String("order_id", orderID),
			slog.Int("attempt", attempt),
			slog.Duration("backoff", backoff))
		if err := p.sleep(ctx, backoff); err != nil {
			return ebaygo.OrderDetail{}, SanitizeError(err)
		}
	}
}

// inRange compares calendar dates, each read in its value's own location, as
// ebay-go's ListRange does.
func inRange(date, start, end time.Time) bool {
	day := date.Format(time.DateOnly)
	return day >= start.Format(time.DateOnly) && day <= end.Format(time.DateOnly)
}

// isCanceledStatus matches only statuses of a whole canceled order. Others,
// such as "Cancellation requested", may belong to a charged order.
func isCanceledStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "canceled", "cancelled", "order canceled", "order cancelled":
		return true
	default:
		return false
	}
}

// SupportsDeliveryTips is false because eBay orders have no tips.
func (p *Provider) SupportsDeliveryTips() bool { return false }

// SupportsRefunds is false because refunded orders are skipped.
func (p *Provider) SupportsRefunds() bool { return false }

// SupportsBulkFetch is true because the purchase list covers a date range.
func (p *Provider) SupportsBulkFetch() bool { return true }

// GetRateLimit returns the pause between order-detail requests.
func (p *Provider) GetRateLimit() time.Duration { return p.rateLimit }

// HealthCheck verifies that the saved sign-in still works.
func (p *Provider) HealthCheck(ctx context.Context) error {
	if p.client == nil {
		return errNoClient
	}
	if err := p.client.HealthCheck(ctx); err != nil {
		return fmt.Errorf("ebay health check failed: %w", SanitizeError(err))
	}
	return nil
}

var _ providers.OrderProvider = (*Provider)(nil)
