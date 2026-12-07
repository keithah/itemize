package ebay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"testing"
	"time"

	ebaygo "github.com/keithah/ebay-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

const (
	id1 = "00-00000-00001"
	id2 = "00-00000-00002"
	id3 = "00-00000-00003"
)

type fakeClient struct {
	summaries  []ebaygo.OrderSummary
	listErr    error
	details    map[string]ebaygo.OrderDetail
	errs       map[string][]error // consumed one per call
	healthErr  error
	checks     int
	requested  []string
	start, end time.Time
}

func (f *fakeClient) ListRange(_ context.Context, start, end time.Time) ([]ebaygo.OrderSummary, error) {
	f.start, f.end = start, end
	return f.summaries, f.listErr
}

func (f *fakeClient) GetOrder(_ context.Context, id string) (ebaygo.OrderDetail, error) {
	f.requested = append(f.requested, id)
	if errs := f.errs[id]; len(errs) > 0 {
		f.errs[id] = errs[1:]
		return ebaygo.OrderDetail{}, fmt.Errorf("get order %s: %w", id, errs[0])
	}
	return f.details[id], nil
}

func (f *fakeClient) HealthCheck(context.Context) error {
	f.checks++
	return f.healthErr
}

// newFake returns a client with one good order per ID, all placed on March 4.
func newFake(ids ...string) *fakeClient {
	f := &fakeClient{details: map[string]ebaygo.OrderDetail{}, errs: map[string][]error{}}
	for _, id := range ids {
		d := discountedOrder()
		d.ID = id
		f.details[id] = d
		f.summaries = append(f.summaries, ebaygo.OrderSummary{
			ID: id, OrderDate: time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC), Total: d.OrderTotal, Currency: "USD", Status: "Delivered",
		})
	}
	return f
}

func (f *fakeClient) edit(id string, change func(*ebaygo.OrderDetail)) {
	d := f.details[id]
	change(&d)
	f.details[id] = d
}

type harness struct {
	*Provider
	logs   *bytes.Buffer
	sleeps []time.Duration
}

func newHarness(client ebayClient) *harness {
	h := &harness{logs: &bytes.Buffer{}}
	h.Provider = newProvider(client, slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), time.Second)
	h.sleep = func(ctx context.Context, d time.Duration) error {
		h.sleeps = append(h.sleeps, d)
		return ctx.Err()
	}
	return h
}

var march = providers.FetchOptions{
	StartDate: time.Date(2026, 3, 1, 15, 0, 0, 0, time.UTC),
	EndDate:   time.Date(2026, 3, 31, 9, 0, 0, 0, time.UTC),
}

func orderIDs(orders []providers.Order) []string {
	ids := []string{}
	for _, o := range orders {
		ids = append(ids, o.GetID())
	}
	return ids
}

func TestProviderIdentity(t *testing.T) {
	p := NewProvider(nil, nil, 0)
	assert.Equal(t, "ebay", p.Name())
	assert.Equal(t, "eBay", p.DisplayName())
	assert.Equal(t, 2*time.Second, p.GetRateLimit())
	assert.False(t, p.SupportsDeliveryTips())
	assert.False(t, p.SupportsRefunds())
	assert.True(t, p.SupportsBulkFetch())

	assert.Equal(t, 5*time.Second, NewProvider(&ebaygo.Client{}, slog.Default(), 5*time.Second).GetRateLimit())
}

func TestNilClient(t *testing.T) {
	p := NewProvider(nil, nil, 0)
	_, err := p.FetchOrders(context.Background(), march)
	require.ErrorIs(t, err, errNoClient)
	_, err = p.GetOrderDetails(context.Background(), id1)
	require.ErrorIs(t, err, errNoClient)
	require.ErrorIs(t, p.HealthCheck(context.Background()), errNoClient)
}

func TestFetchOrders(t *testing.T) {
	f := newFake(id1, id2)
	h := newHarness(f)
	orders, err := h.FetchOrders(context.Background(), march)
	require.NoError(t, err)
	assert.Equal(t, []string{id1, id2}, orderIDs(orders))
	assert.Equal(t, march.StartDate, f.start)
	assert.Equal(t, march.EndDate, f.end)
	assert.Equal(t, []time.Duration{time.Second}, h.sleeps, "one pause between two detail requests")
}

func TestFetchOrdersEmptyList(t *testing.T) {
	orders, err := newHarness(newFake()).FetchOrders(context.Background(), march)
	require.NoError(t, err)
	assert.Empty(t, orders)
}

func TestFetchOrdersSkipsBeforeDetails(t *testing.T) {
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	f := newFake(id1)
	base := f.summaries[0]
	add := func(id, status string, date time.Time) {
		s := base
		s.ID, s.Status, s.OrderDate = id, status, date
		f.summaries = append(f.summaries, s)
		d := f.details[id1]
		d.ID = id
		f.details[id] = d
	}
	add(id1, "Delivered", day(3, 4)) // duplicate
	add("00-00000-00010", "Canceled", day(3, 4))
	add("00-00000-00011", "Order cancelled", day(3, 4))
	add("00-00000-00012", "Delivered", day(2, 28))
	add("00-00000-00013", "Delivered", day(4, 1))
	add("00-00000-00014", "Cancellation requested", day(3, 1))
	add("00-00000-00015", "Delivered", day(3, 31))

	_, err := newHarness(f).FetchOrders(context.Background(), march)
	require.NoError(t, err)
	assert.Equal(t, []string{id1, "00-00000-00014", "00-00000-00015"}, f.requested)
}

func TestFetchOrdersIgnoresZeroListTotal(t *testing.T) {
	f := newFake(id1)
	f.summaries[0].Total = 0
	orders, err := newHarness(f).FetchOrders(context.Background(), march)
	require.NoError(t, err)
	assert.Len(t, orders, 1)
}

func TestFetchOrdersHonorsMaxOrders(t *testing.T) {
	f := newFake(id1, id2, id3)
	f.edit(id1, func(d *ebaygo.OrderDetail) { d.Canceled = true })
	opts := march
	opts.MaxOrders = 1
	orders, err := newHarness(f).FetchOrders(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{id2}, orderIDs(orders))
	assert.Equal(t, []string{id1, id2}, f.requested)
}

// TestUnsyncableOrders checks that both entry points apply the same rules.
func TestUnsyncableOrders(t *testing.T) {
	refund := func(amount float64) func(*ebaygo.OrderDetail) {
		return func(d *ebaygo.OrderDetail) {
			d.AmountPaid, d.TotalRefunded = d.OrderTotal, amount
			d.OrderTotal = fromCents(toCents(d.OrderTotal) - toCents(amount))
		}
	}
	tests := []struct {
		name   string
		change func(*ebaygo.OrderDetail)
		reason string
		level  string
	}{
		{"canceled", func(d *ebaygo.OrderDetail) { d.Canceled = true }, "was canceled", "DEBUG"},
		{"fully refunded", refund(103.92), "fully refunded", "DEBUG"},
		{"refunded all but a cent", refund(103.91), "fully refunded", "DEBUG"},
		{"refunded all but two cents", refund(103.90), "partially refunded", "WARN"},
		{"partially refunded", refund(20), "partially refunded", "WARN"},
		{"uncharged", func(d *ebaygo.OrderDetail) { d.OrderTotal = 0 }, "nothing was charged", "DEBUG"},
		{"currency unknown", func(d *ebaygo.OrderDetail) { d.Currency = "" }, "currency is unknown", "WARN"},
		{"less than a cent per item", func(d *ebaygo.OrderDetail) { d.OrderTotal = 0.01 }, "less than a cent per item", "WARN"},
		{"no items", func(d *ebaygo.OrderDetail) { d.Items = nil }, "no items", "WARN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(id1, id2)
			f.edit(id1, tt.change)
			h := newHarness(f)

			orders, err := h.FetchOrders(context.Background(), march)
			require.NoError(t, err)
			assert.Equal(t, []string{id2}, orderIDs(orders))
			assert.Regexp(t, `level=`+tt.level+` msg="skipping ebay order" order_id=`+id1+` reason=".*`+tt.reason, h.logs.String())

			order, err := h.GetOrderDetails(context.Background(), id1)
			require.ErrorContains(t, err, tt.reason)
			assert.Nil(t, order)
		})
	}
}

func TestFetchOrdersKeepsForeignOrders(t *testing.T) {
	f := newFake(id1, id2, id3)
	f.edit(id2, func(d *ebaygo.OrderDetail) { d.Currency = "EUR" })
	orders, err := newHarness(f).FetchOrders(context.Background(), march)
	require.NoError(t, err)
	assert.Equal(t, []string{id2, id1, id3}, orderIDs(orders), "foreign orders come first")
}

func TestFetchOrdersIsolatedFailures(t *testing.T) {
	for _, cause := range []error{ebaygo.ErrUnexpectedResponse, ebaygo.ErrUnsupportedOrder, ebaygo.ErrOrderNotFound, &ebaygo.APIError{StatusCode: 400}} {
		t.Run(cause.Error(), func(t *testing.T) {
			f := newFake(id1, id2)
			f.errs[id1] = []error{cause}
			h := newHarness(f)
			orders, err := h.FetchOrders(context.Background(), march)
			require.NoError(t, err)
			assert.Equal(t, []string{id2}, orderIDs(orders))
			assert.Contains(t, h.logs.String(), "level=WARN msg=\"failed to fetch ebay order details, skipping\" order_id="+id1)
		})
	}
}

func TestFetchOrdersAllDetailsFail(t *testing.T) {
	f := newFake(id1, id2, id3)
	f.errs[id1] = []error{ebaygo.ErrUnexpectedResponse}
	f.edit(id2, func(d *ebaygo.OrderDetail) { d.Items = nil })
	f.summaries[2].ID = "malformed"
	orders, err := newHarness(f).FetchOrders(context.Background(), march)
	require.ErrorContains(t, err, "could not read 3 ebay orders in a row")
	assert.Nil(t, orders)
	assert.NotContains(t, f.requested, "malformed")
}

// With no usable order, a fault must not look like an empty success, even
// beside a refunded order. Orders that itemize does not support are no fault.
func TestFetchOrdersNoUsableOrders(t *testing.T) {
	unexpected, unsupported, notFound := ebaygo.ErrUnexpectedResponse, ebaygo.ErrUnsupportedOrder, ebaygo.ErrOrderNotFound
	tests := []struct {
		name     string
		failures []error // one per order; nil is a refunded order
		wantErr  string
	}{
		{"all refunded", []error{nil, nil}, ""},
		{"unreadable beside refunded", []error{unexpected, unexpected, nil}, "(2 skipped)"},
		{"one unreadable beside refunded", []error{unexpected, nil}, "(1 skipped)"},
		{"rejected request beside refunded", []error{&ebaygo.APIError{StatusCode: 400}, nil}, "(1 skipped)"},
		{"one unsupported", []error{unsupported}, ""},
		{"one not found", []error{notFound}, ""},
		{"one unsupported beside refunded", []error{unsupported, nil}, ""},
		{"several unsupported", []error{unsupported, unsupported}, ""},
		{"several unsupported beside refunded", []error{unsupported, unsupported, nil}, ""},
		{"several not found", []error{notFound, notFound}, "(2 skipped)"},
		{"several not found beside refunded", []error{notFound, notFound, nil}, ""},
		{"several not found beside unsupported", []error{notFound, notFound, unsupported}, ""},
		{"one unsupported and one unreadable", []error{unsupported, unexpected}, "(2 skipped)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake([]string{id1, id2, id3}[:len(tt.failures)]...)
			for i, s := range f.summaries {
				if tt.failures[i] != nil {
					f.errs[s.ID] = []error{tt.failures[i]}
				} else {
					f.edit(s.ID, func(d *ebaygo.OrderDetail) { d.AmountPaid, d.TotalRefunded = d.OrderTotal, d.OrderTotal })
				}
			}
			orders, err := newHarness(f).FetchOrders(context.Background(), march)
			assert.Empty(t, orders)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "failed to fetch any ebay order details "+tt.wantErr)
			}
		})
	}
}

// A block that itemize does not recognize looks like a run of unreadable orders.
func TestFetchOrdersUnrecognizedBlock(t *testing.T) {
	const id4, id5 = "00-00000-00004", "00-00000-00005"
	bad := func(f *fakeClient, ids ...string) *fakeClient {
		for _, id := range ids {
			f.errs[id] = []error{ebaygo.ErrUnexpectedResponse}
		}
		return f
	}

	t.Run("three in a row abort", func(t *testing.T) {
		f := bad(newFake(id1, id2, id3, id4, id5), id2, id3, id4, id5)
		_, err := newHarness(f).FetchOrders(context.Background(), march)
		require.ErrorContains(t, err, "could not read 3 ebay orders in a row")
		assert.Equal(t, []string{id1, id2, id3, id4}, f.requested)
	})
	t.Run("a readable order resets the count", func(t *testing.T) {
		f := bad(newFake(id1, id2, id3, id4, id5), id1, id2, id4)
		orders, err := newHarness(f).FetchOrders(context.Background(), march)
		require.NoError(t, err)
		assert.Equal(t, []string{id3, id5}, orderIDs(orders))
		assert.Zero(t, f.checks)
	})
	t.Run("so does an unsupported one", func(t *testing.T) {
		f := bad(newFake(id1, id2, id3, id4, id5), id2, id3, id5)
		f.errs[id4] = []error{ebaygo.ErrUnsupportedOrder}
		_, err := newHarness(f).FetchOrders(context.Background(), march)
		require.NoError(t, err)
	})
	t.Run("last order unreadable and eBay still answers", func(t *testing.T) {
		f := bad(newFake(id1, id2), id2)
		h := newHarness(f)
		orders, err := h.FetchOrders(context.Background(), march)
		require.NoError(t, err)
		assert.Equal(t, []string{id1}, orderIDs(orders))
		assert.Equal(t, 1, f.checks)
		assert.Len(t, h.sleeps, 2, "the check is paced like an order request")
	})
	t.Run("last order unreadable and eBay blocks", func(t *testing.T) {
		f := bad(newFake(id1, id2), id2)
		f.healthErr = ebaygo.ErrCaptcha
		_, err := newHarness(f).FetchOrders(context.Background(), march)
		require.ErrorContains(t, err, "bot check")
	})
}

func TestFetchOrdersSystemicFailuresAbort(t *testing.T) {
	tests := []struct {
		cause error
		kind  ErrorKind
	}{
		{ebaygo.ErrAuthRequired, ErrorKindAuth},
		{ebaygo.ErrCaptcha, ErrorKindCaptcha},
		{ebaygo.ErrDailyLimit, ErrorKindDailyLimit},
		{&ebaygo.APIError{StatusCode: 503}, ErrorKindAPI},
		{&ebaygo.APIError{StatusCode: 403}, ErrorKindAPI},
		{&ebaygo.APIError{StatusCode: 307}, ErrorKindAPI},
		{io.ErrUnexpectedEOF, ErrorKindNetwork},
		{context.Canceled, ErrorKindCanceled},
		{context.DeadlineExceeded, ErrorKindCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.cause.Error(), func(t *testing.T) {
			f := newFake(id1, id2, id3)
			f.errs[id2] = []error{tt.cause}
			orders, err := newHarness(f).FetchOrders(context.Background(), march)
			var ebayErr *Error
			require.ErrorAs(t, err, &ebayErr)
			assert.Equal(t, tt.kind, ebayErr.Kind)
			assert.Nil(t, orders)
			assert.Equal(t, []string{id1, id2}, f.requested)
		})
	}
}

func TestFetchOrdersListErrorsAbort(t *testing.T) {
	for _, cause := range []error{ebaygo.ErrUnexpectedResponse, ebaygo.ErrAuthRequired, ebaygo.ErrRateLimited} {
		f := newFake(id1)
		f.listErr = cause
		_, err := newHarness(f).FetchOrders(context.Background(), march)
		require.ErrorContains(t, err, "failed to list ebay orders")
		assert.Empty(t, f.requested)
	}
}

func TestRateLimitRetry(t *testing.T) {
	limited := ebaygo.ErrRateLimited

	t.Run("recovers", func(t *testing.T) {
		f := newFake(id1)
		f.errs[id1] = []error{limited, limited}
		h := newHarness(f)
		orders, err := h.FetchOrders(context.Background(), march)
		require.NoError(t, err)
		assert.Len(t, orders, 1)
		assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, h.sleeps)
	})
	t.Run("gives up and aborts", func(t *testing.T) {
		f := newFake(id1, id2)
		f.errs[id1] = []error{limited, limited, limited}
		_, err := newHarness(f).FetchOrders(context.Background(), march)
		require.ErrorContains(t, err, "rate-limited")
		assert.Equal(t, []string{id1, id1, id1}, f.requested)
	})
	t.Run("canceled while backing off", func(t *testing.T) {
		f := newFake(id1)
		f.errs[id1] = []error{limited}
		h := newHarness(f)
		h.sleep = func(context.Context, time.Duration) error { return context.Canceled }
		_, err := h.FetchOrders(context.Background(), march)
		require.ErrorIs(t, err, context.Canceled)
		assert.Len(t, f.requested, 1)
	})
}

func TestFetchOrdersCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := newFake(id1)
	_, err := newHarness(f).FetchOrders(ctx, march)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, f.requested)

	f = newFake(id1, id2)
	h := newHarness(f)
	h.sleep = func(context.Context, time.Duration) error { return context.Canceled }
	_, err = h.FetchOrders(context.Background(), march)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{id1}, f.requested)
}

func TestGetOrderDetails(t *testing.T) {
	f := newFake(id1)
	h := newHarness(f)
	order, err := h.GetOrderDetails(context.Background(), id1)
	require.NoError(t, err)
	assert.Equal(t, id1, order.GetID())

	// The orchestrator looks the order up by the ID it was given, so accepting
	// a padded ID here would find the order and then silently skip it.
	for _, id := range []string{"abc", " " + id1 + " "} {
		_, err = h.GetOrderDetails(context.Background(), id)
		require.ErrorContains(t, err, "not an ebay order number")
	}
	assert.Equal(t, []string{id1}, f.requested, "a malformed ID is not requested")

	f.errs[id1] = []error{ebaygo.ErrOrderNotFound, ebaygo.ErrAuthRequired}
	_, err = h.GetOrderDetails(context.Background(), id1)
	require.ErrorContains(t, err, "no such order")
	_, err = h.GetOrderDetails(context.Background(), id1)
	require.ErrorContains(t, err, "itemize ebay setup")
}

func TestHealthCheck(t *testing.T) {
	f := newFake()
	require.NoError(t, newHarness(f).HealthCheck(context.Background()))
	f.healthErr = ebaygo.ErrAuthRequired
	require.ErrorContains(t, newHarness(f).HealthCheck(context.Background()), "itemize ebay setup")
}

func TestSanitizeError(t *testing.T) {
	require.NoError(t, SanitizeError(nil))

	const secret = "/Users/someone/private"
	tests := []struct {
		err  error
		kind ErrorKind
	}{
		{ebaygo.ErrEmptyCookieFile, ErrorKindCookieFile},
		{ebaygo.ErrInvalidCookieFile, ErrorKindCookieFile},
		{&fs.PathError{Op: "open", Path: secret, Err: fs.ErrNotExist}, ErrorKindCookieFile},
		{&fs.PathError{Op: "open", Path: secret, Err: fs.ErrPermission}, ErrorKindCookieFile},
		{ebaygo.ErrUnexpectedResponse, ErrorKindUnexpected},
		{ebaygo.ErrUnsupportedOrder, ErrorKindUnsupported},
		{errors.New("other"), ErrorKindNetwork},
	}
	for _, tt := range tests {
		got := SanitizeError(fmt.Errorf("%s: %w", secret, tt.err))
		var ebayErr *Error
		require.ErrorAs(t, got, &ebayErr)
		assert.Equal(t, tt.kind, ebayErr.Kind)
		assert.NotContains(t, got.Error(), secret)
		assert.NoError(t, errors.Unwrap(got), "the original error must not be reachable")
		assert.Same(t, ebayErr, SanitizeError(fmt.Errorf("wrapped: %w", got)))
	}
}

func TestSleepContext(t *testing.T) {
	require.NoError(t, sleepContext(context.Background(), time.Nanosecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, sleepContext(ctx, time.Hour), context.Canceled)
}

func TestMatchesMerchant(t *testing.T) {
	var p providers.MerchantMatcher = NewProvider(nil, nil, 0)
	for name, want := range map[string]bool{
		"eBay": true, "EBAY": true, "Offer:eBay": true, "eBay O*12-34567-89012": true, "eBay Commerce Inc.": true,
		"Dothebay More": false, "": false,
	} {
		assert.Equal(t, want, p.MatchesMerchant(name), name)
	}
}
