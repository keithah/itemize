package bestbuy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/adapters/providers/bestbuy/browser"
)

// fakeSite answers the three requests the provider makes. All data is invented.
type fakeSite struct {
	entries  map[int][]map[string]any // by year, in the order the site lists them
	online   map[string]string
	store    map[string]string
	respond  func(req browser.Request) (*browser.Response, error) // overrides when non-nil
	openErr  error
	requests []browser.Request
	opened   int
	closed   int
}

func (f *fakeSite) open(context.Context) (Page, error) {
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.opened++
	return f, nil
}

func (f *fakeSite) Close() error { f.closed++; return nil }

func (f *fakeSite) Fetch(_ context.Context, req browser.Request) (*browser.Response, error) {
	f.requests = append(f.requests, req)
	if f.respond != nil {
		if resp, err := f.respond(req); resp != nil || err != nil {
			return resp, err
		}
	}
	switch {
	case req.Path == graphQLPath:
		var q struct {
			Variables struct{ Offset, Limit, Year int }
		}
		if err := json.Unmarshal([]byte(req.Body), &q); err != nil {
			return nil, err
		}
		all := f.entries[q.Variables.Year]
		lo := min(q.Variables.Offset, len(all))
		hi := min(lo+q.Variables.Limit, len(all))
		page := all[lo:hi]
		if page == nil {
			page = []map[string]any{}
		}
		body, err := json.Marshal(map[string]any{"data": map[string]any{"customer": map[string]any{"purchaseHistoryOrdersExperience": map[string]any{
			"closedOrdersAndTransactions": map[string]any{"entries": page, "pageInfo": map[string]any{"hasNext": hi < len(all)}},
			"openOrders":                  map[string]any{"entries": []any{}, "pageInfo": map[string]any{"hasNext": false}},
		}}}})
		return &browser.Response{Status: 200, Path: graphQLPath, Body: string(body)}, err
	case strings.HasPrefix(req.Path, onlineOrderPath):
		if body, ok := f.online[strings.TrimPrefix(req.Path, onlineOrderPath)]; ok {
			return &browser.Response{Status: 200, Path: req.Path, Body: body}, nil
		}
	case strings.HasPrefix(req.Path, storePurchasePath):
		u, err := url.Parse(req.Path)
		if err != nil {
			return nil, err
		}
		if body, ok := f.store[u.Query().Get("purchaseKey")]; ok {
			return &browser.Response{Status: 200, Path: storePurchasePath, Body: `<html><script>window.x = {"detail":{"purchase":` + body + `,"esi":{}}};</script></html>`}, nil
		}
	}
	return &browser.Response{Status: 404, Path: req.Path, Body: "{}"}, nil
}

func entry(id, kind, created string, total float64) map[string]any {
	return map[string]any{"id": id, "orderType": kind, "created": created, "orderTotal": total}
}

const onlineBody = `{"order":{"userOrderId":"BBY01-100000000001","created":"2026-05-10T21:00:00-05:00",
"price":{"orderTotal":160.00,"totalTax":15.00,"shippingTotal":5.00,"currency":"USD"},
"payments":[{"type":"creditCard","isActive":true}],
"invoices":[{"invoiceDate":"20260518","invoiceTotal":"160.0"},{"invoiceDate":"20260510","invoiceTotal":"0.0"}],
"items":[
 {"sku":"1111111","quantity":2,"price":{"itemTotal":115.00,"totalTax":10.00,"totalShippingPrice":5.00},"metadata":{"catalog":{"names":{"display":"Sample - Game  Controller"}}}},
 {"sku":"2222222","quantity":1,"price":{"itemTotal":45.00,"totalTax":5.00},"metadata":{"catalog":{"names":{"display":"Sample Cable"}}}},
 {"sku":"3333333","quantity":1,"price":{"itemTotal":0},"metadata":{"catalog":{"names":{"display":"Free Trial"}}}}]}}`

// storeBody's receipt says "Total 21.50".
const storeBody = `{"receiptData":"VG90YWwgMjEuNTAK","salesTax":1.5,"purchasedDate":"2026-05-20T20:10:41-0600","purchaseKey":"100 2 3003 052026","total":21.5,
"items":[{"quantity":2,"extendedAmount":20.0,"sku":{"id":"4444444","description":"Sample - Ink"}},{"quantity":1,"extendedAmount":0,"sku":{"id":"5","description":"Gift"}}]}`

func newSite() *fakeSite {
	return &fakeSite{
		entries: map[int][]map[string]any{2026: {
			entry("BBY01-100000000001", "online", "2026-05-11T02:00:00.000Z", 160),
			entry("100 2 3003 052026", "store", "2026-05-21T02:10:41.000Z", 21.5),
			entry("100 2 3004 052126", "store", "2026-05-21T19:10:41.000Z", -21.5),
		}},
		online: map[string]string{"BBY01-100000000001": onlineBody},
		store:  map[string]string{"100 2 3003 052026": storeBody},
	}
}

func newTestProvider(f *fakeSite) *Provider {
	p := NewProvider(f.open, nil, 0)
	p.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	return p
}

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func window() providers.FetchOptions {
	return providers.FetchOptions{StartDate: day(2026, 5, 14), EndDate: day(2026, 5, 28)}
}

func TestFetchOrders_OnlineAndStore(t *testing.T) {
	f := newSite()
	orders, err := newTestProvider(f).FetchOrders(context.Background(), window())
	require.NoError(t, err)
	require.Len(t, orders, 2)
	assert.Equal(t, 1, f.opened)
	assert.Equal(t, 1, f.closed)

	store, online := orders[0], orders[1]
	assert.Equal(t, "bby-store-100-2-3003-052026", store.GetID())
	assert.Equal(t, day(2026, 5, 20), store.GetDate(), "the store's local day, not the UTC day")
	assert.InDelta(t, 21.5, store.GetTotal(), 1e-9)
	assert.InDelta(t, 20, store.GetSubtotal(), 1e-9)
	assert.InDelta(t, 1.5, store.GetTax(), 1e-9)
	require.Len(t, store.GetItems(), 1, "free lines are dropped")
	assert.InDelta(t, 10, store.GetItems()[0].GetUnitPrice(), 1e-9)

	assert.Equal(t, "BBY01-100000000001", online.GetID())
	assert.Equal(t, "bestbuy", online.GetProviderName())
	assert.Equal(t, day(2026, 5, 18), online.GetDate(), "dated by the paid invoice; ordered 8 days earlier, before the window")
	assert.InDelta(t, 5, online.GetFees(), 1e-9)
	assert.InDelta(t, 140, online.GetSubtotal(), 1e-9)
	items := online.GetItems()
	require.Len(t, items, 2)
	assert.Equal(t, "Sample - Game Controller", items[0].GetName())
	assert.InDelta(t, 100, items[0].GetPrice(), 1e-9, "without its tax and shipping")
	assert.InDelta(t, 50, items[0].GetUnitPrice(), 1e-9)
	assert.Equal(t, "1111111", items[0].GetSKU())
	assert.Equal(t, "Order #BBY01-100000000001", providers.OrderReference(online))
	assert.Equal(t, "Receipt: 100 2 3003 052026", providers.OrderReference(store))
}

func TestFetchOrders_ExcludesChargesOutsideWindow(t *testing.T) {
	opts := window()
	opts.StartDate = day(2026, 5, 19)
	orders, err := newTestProvider(newSite()).FetchOrders(context.Background(), opts)
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "bby-store-100-2-3003-052026", orders[0].GetID())
}

func TestFetchOrders_PagesAndYears(t *testing.T) {
	f := &fakeSite{entries: map[int][]map[string]any{}, store: map[string]string{}}
	add := func(year int, key, purchased, created string) {
		f.entries[year] = append(f.entries[year], entry(key, "store", created, 21.5))
		f.store[key] = strings.NewReplacer("100 2 3003 052026", key, "2026-05-20T20:10:41-0600", purchased).Replace(storeBody)
	}
	for i := range 12 {
		add(2027, fmt.Sprintf("1 1 %d 010227", i), "2027-01-02T10:00:00-0600", "2027-01-02T16:00:00.000Z")
	}
	add(2026, "1 1 99 123026", "2026-12-30T10:00:00-0600", "2026-12-30T16:00:00.000Z")
	opts := providers.FetchOptions{StartDate: day(2026, 12, 28), EndDate: day(2027, 1, 5)}
	orders, err := newTestProvider(f).FetchOrders(context.Background(), opts)
	require.NoError(t, err)
	assert.Len(t, orders, 13)

	opts.MaxOrders = 3
	orders, err = newTestProvider(f).FetchOrders(context.Background(), opts)
	require.NoError(t, err)
	assert.Len(t, orders, 3)
}

// Each of these has no single card charge equal to its total, or cannot be
// trusted, so it must not reach Monarch.
func TestFetchOrders_SkipsUnusableOnlineOrders(t *testing.T) {
	cases := map[string][2]string{
		"amounts do not add up":   {`"itemTotal":45.00`, `"itemTotal":44.00`},
		"two charges":             {`"invoiceTotal":"0.0"`, `"invoiceTotal":"10.0"`},
		"not charged yet":         {`"invoiceTotal":"160.0"`, `"invoiceTotal":"0.0"`},
		"partly charged":          {`"invoiceTotal":"160.0"`, `"invoiceTotal":"100.0"`},
		"two payment methods":     {`"payments":[`, `"payments":[{"type":"giftCard","isActive":true},`},
		"paid by gift card":       {`"type":"creditCard"`, `"type":"giftCard"`},
		"foreign currency":        {`"currency":"USD"`, `"currency":"CAD"`},
		"a different order":       {`"userOrderId":"BBY01-100000000001"`, `"userOrderId":"BBY01-1"`},
		"unreadable invoice date": {`20260518`, `soon`},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSite()
			changed := strings.Replace(onlineBody, edit[0], edit[1], 1)
			require.NotEqual(t, onlineBody, changed)
			f.online["BBY01-100000000001"] = changed
			orders, err := newTestProvider(f).FetchOrders(context.Background(), window())
			require.NoError(t, err)
			require.Len(t, orders, 1)
			assert.Equal(t, "bby-store-100-2-3003-052026", orders[0].GetID())

			_, err = newTestProvider(f).GetOrderDetails(context.Background(), "BBY01-100000000001")
			assert.Error(t, err)
		})
	}
}

func TestFetchOrders_SkipsStoreExchange(t *testing.T) {
	f := newSite()
	f.store["100 2 3003 052026"] = strings.Replace(strings.Replace(storeBody, `"extendedAmount":20.0`, `"extendedAmount":30.0`, 1), `"extendedAmount":0`, `"extendedAmount":-10.0`, 1)
	orders, err := newTestProvider(f).FetchOrders(context.Background(), window())
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "BBY01-100000000001", orders[0].GetID())
}

func TestFetchOrders_AllUnreadableIsAnError(t *testing.T) {
	f := newSite()
	f.online = nil
	f.store = nil
	_, err := newTestProvider(f).FetchOrders(context.Background(), window())
	require.Error(t, err, "a changed site must not look like an empty success")
}

func TestFetchOrders_NotYetChargedOnlyIsNotAnError(t *testing.T) {
	f := newSite()
	f.entries[2026] = f.entries[2026][:1]
	f.online["BBY01-100000000001"] = strings.Replace(onlineBody, `"160.0"`, `"0.0"`, 1)
	orders, err := newTestProvider(f).FetchOrders(context.Background(), window())
	require.NoError(t, err)
	assert.Empty(t, orders)
}

func TestFetchOrders_SystemicFailuresStop(t *testing.T) {
	reply := func(status int, path, body string) func(browser.Request) (*browser.Response, error) {
		return func(req browser.Request) (*browser.Response, error) {
			if path == "" {
				path = req.Path
			}
			return &browser.Response{Status: status, Path: path, Body: body}, nil
		}
	}
	cases := map[string]struct {
		respond func(browser.Request) (*browser.Response, error)
		want    error
	}{
		"graphql 401 inside a 200": {reply(200, "", `{"errors":[{"message":"x","extensions":{"code":"401"}}]}`), browser.ErrSignedOut},
		"numeric code":             {reply(200, "", `{"errors":[{"extensions":{"code":401}}]}`), browser.ErrSignedOut},
		"unauthorized code":        {reply(200, "", `{"errors":[{"extensions":{"code":"UNAUTHORIZED"}}]}`), browser.ErrSignedOut},
		"http 401":                 {reply(401, "", ``), browser.ErrSignedOut},
		"redirected to sign-in":    {reply(200, "/identity/signin", `<html>`), browser.ErrSignedOut},
		"blocked":                  {reply(403, "", `denied`), errBlocked},
		"rate limited":             {reply(429, "", ``), errRateLimited},
		"server error":             {reply(503, "", ``), errServer},
		"shape change":             {reply(200, "", `{"data":{"customer":{}}}`), errUnexpected},
		"null list":                {reply(200, "", `{"data":{"customer":{"purchaseHistoryOrdersExperience":{}}}}`), errUnexpected},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSite()
			f.respond = tc.respond
			_, err := newTestProvider(f).FetchOrders(context.Background(), window())
			require.ErrorIs(t, err, tc.want)
			assert.Equal(t, 1, f.closed)
			assert.NotContains(t, err.Error(), "denied")
		})
	}

	t.Run("sign-out between orders", func(t *testing.T) {
		f := newSite()
		f.respond = func(req browser.Request) (*browser.Response, error) {
			if strings.HasPrefix(req.Path, onlineOrderPath) { // after the store purchase
				return &browser.Response{Status: 200, Path: "/identity/signin"}, nil
			}
			return nil, nil
		}
		orders, err := newTestProvider(f).FetchOrders(context.Background(), window())
		require.ErrorIs(t, err, browser.ErrSignedOut)
		assert.Empty(t, orders)
		assert.Len(t, f.requests, 3)
	})
}

func TestGetOrderDetails(t *testing.T) {
	p := newTestProvider(newSite())
	for _, id := range []string{"BBY01-100000000001", "bby-store-100-2-3003-052026"} {
		order, err := p.GetOrderDetails(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, id, order.GetID())
	}
	f := newSite()
	for _, id := range []string{"", "../cart", "bby-store-1-2", "BBY01-1/../../x", "BBY01-1?x=1"} {
		_, err := newTestProvider(f).GetOrderDetails(context.Background(), id)
		require.Error(t, err, id)
	}
	assert.Zero(t, f.opened, "a malformed ID must not open a browser")
}

func TestHealthCheck(t *testing.T) {
	f := newSite()
	require.NoError(t, newTestProvider(f).HealthCheck(context.Background()))
	assert.Len(t, f.requests, 1)
	f.openErr = browser.ErrSignedOut
	require.ErrorIs(t, newTestProvider(f).HealthCheck(context.Background()), browser.ErrSignedOut)
}

func TestFetchOrders_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newTestProvider(newSite()).FetchOrders(ctx, window())
	require.True(t, errors.Is(err, context.Canceled))
}

func TestProviderIdentity(t *testing.T) {
	p := NewProvider(newSite().open, nil, 3*time.Second)
	assert.Equal(t, "bestbuy", p.Name())
	assert.Equal(t, "Best Buy", p.DisplayName())
	assert.Equal(t, 3*time.Second, p.GetRateLimit())
	assert.False(t, p.SupportsRefunds())
	assert.False(t, p.SupportsDeliveryTips())
	assert.True(t, p.SupportsBulkFetch())
}

// Small items, such as drinks, have no description in the purchase data.
func TestParseStorePurchase_ItemNameFallbacks(t *testing.T) {
	receipt := base64.StdEncoding.EncodeToString([]byte("STORE 100\n4444444    12345       20.00  \n  SAMPLE COLA - 20 OZ.    \n  Sales Tax     1.50 \n  Total  21.50\n"))
	parse := func(sku, receiptData string) (*Order, error) {
		body := strings.Replace(storeBody, `"id":"4444444","description":"Sample - Ink"`, sku, 1)
		body = strings.Replace(body, `"salesTax"`, `"receiptData":"`+receiptData+`","salesTax"`, 1)
		return parseStorePurchase("100 2 3003 052026", purchaseMarker+body)
	}
	cases := map[string]struct{ sku, receipt, want string }{
		"receipt text":        {`"id":"4444444","brand":"Sample&reg;","modelNumber":"12345"`, receipt, "Sample® SAMPLE COLA - 20 OZ."},
		"not on the receipt":  {`"id":"444","brand":"Sample&reg;","modelNumber":"BOTTLE FEE"`, receipt, "Sample® BOTTLE FEE"},
		"receipt without it":  {`"id":"4444444","brand":"Sample","modelNumber":"BOTTLE FEE"`, base64.StdEncoding.EncodeToString([]byte("Total 21.50")), "Sample BOTTLE FEE"},
		"description escapes": {`"id":"4444444","description":"A &amp; B"`, receipt, "A & B"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			order, err := parse(tc.sku, tc.receipt)
			require.NoError(t, err)
			assert.Equal(t, tc.want, order.GetItems()[0].GetName())
		})
	}
	_, err := parse(`"id":"1"`, receipt)
	require.ErrorIs(t, err, errUnexpected)
}

// Best Buy's purchase data leaves out state recycling fees. Only the printed
// receipt has the amount that was charged.
func TestParseStorePurchase_ReceiptTotals(t *testing.T) {
	const sums = "4444444  12345  20.00\n  SAMPLE INK\n  ----------\n  Subtotal  20.00\n  Sales Tax  1.50\n"
	cases := map[string]struct {
		receipt     string
		total, fees float64
		err         error
	}{
		"no fee":             {sums + "  Total  21.50\n*****1111  USD$  21.50\nVISA\n", 21.50, 0, nil},
		"recycling fee":      {sums + "  CBE Waste Recycling Fee  0.60\n  =====\n  Total  22.10\n*****1111  USD$  22.10\n", 22.10, 0.60, nil},
		"thousands":          {sums + "  Sample Fee  1,000.00\n  Total  1,021.50\n", 1021.50, 1000, nil},
		"no total line":      {sums + "  Total Savings:  5.00\n", 0, 0, errReceipt},
		"no receipt":         {"", 0, 0, errReceipt},
		"less than the data": {sums + "  Total  20.00\n", 0, 0, errAmounts},
		"paid in cash":       {sums + "  Total  21.50\n  CASH  40.00\n  CHANGE CASH  18.50\n", 0, 0, errCash},
		"two cards":          {sums + "  Total  21.50\n*****1111  USD$  10.00\nVISA\n*****2222  Keyed  USD$  11.50\n", 0, 0, errTenders},
		"card and other":     {sums + "  Total  21.50\n  SAMPLE TENDER  10.00\n*****1111  USD$  11.50\n", 0, 0, errTenders},
		"cash in a name":     {"4444444  12345  20.00\n  CASH BOX\n  Total  21.50\n*****1111  USD$  21.50\n", 21.50, 0, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			data := base64.StdEncoding.EncodeToString([]byte(tc.receipt))
			body := strings.Replace(storeBody, `"salesTax"`, `"receiptData":"`+data+`","salesTax"`, 1)
			order, err := parseStorePurchase("100 2 3003 052026", purchaseMarker+body)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.total, order.GetTotal())
			assert.Equal(t, tc.fees, order.GetFees())
			assert.Equal(t, 20.0, order.GetSubtotal())
			assert.Equal(t, 1.5, order.GetTax())
		})
	}
}

// Such an order was understood, so it must not fail every sync until it ages out.
func TestFetchOrders_OnlyOrderDoesNotAddUp(t *testing.T) {
	f := newSite()
	f.entries[2026] = f.entries[2026][:1]
	f.online["BBY01-100000000001"] = strings.Replace(onlineBody, `"itemTotal":45.00`, `"itemTotal":44.00`, 1)
	orders, err := newTestProvider(f).FetchOrders(context.Background(), window())
	require.NoError(t, err)
	assert.Empty(t, orders)
}

// A preorder is charged when it ships, weeks after it was placed.
func TestFetchOrders_Preorder(t *testing.T) {
	f := newSite()
	f.entries[2026][0]["created"] = "2026-04-01T02:00:00.000Z"
	orders, err := newTestProvider(f).FetchOrders(context.Background(), window())
	require.NoError(t, err)
	require.Len(t, orders, 2)
	assert.Equal(t, "BBY01-100000000001", orders[1].GetID())
}

// The cap keeps the latest charges, not the latest orders.
func TestFetchOrders_MaxCountsByChargeDate(t *testing.T) {
	f := newSite()
	f.online["BBY01-100000000001"] = strings.Replace(onlineBody, "20260518", "20260522", 1)
	f.entries[2026] = append(f.entries[2026], entry("100 2 3000 051526", "store", "2026-05-15T19:10:41.000Z", 21.5))
	opts := window()
	opts.MaxOrders = 1
	orders, err := newTestProvider(f).FetchOrders(context.Background(), opts)
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "BBY01-100000000001", orders[0].GetID())
	for _, req := range f.requests {
		assert.NotContains(t, req.Path, "051526", "an older store purchase cannot be among the latest charges")
	}
}

// One old order that Best Buy no longer shows must not fail every sync.
func TestFetchOrders_UnreadableOrderBesideOneOutsideTheWindow(t *testing.T) {
	f := newSite()
	f.entries[2026] = []map[string]any{f.entries[2026][0], entry("BBY01-100000000009", "online", "2026-05-12T02:00:00.000Z", 10)}
	opts := window()
	opts.StartDate = day(2026, 5, 22)
	orders, err := newTestProvider(f).FetchOrders(context.Background(), opts)
	require.NoError(t, err)
	assert.Empty(t, orders)
}

// Purchases in two time zones can be in another order by time than by local day.
func TestFetchOrders_MaxAcrossTimeZones(t *testing.T) {
	const west, east = "1 1 1 052026", "2 1 1 052126"
	f := &fakeSite{entries: map[int][]map[string]any{2026: {
		entry(west, "store", "2026-05-21T06:30:00.000Z", 21.5),
		entry(east, "store", "2026-05-21T05:15:00.000Z", 21.5),
	}}, store: map[string]string{
		west: strings.NewReplacer("100 2 3003 052026", west, "2026-05-20T20:10:41-0600", "2026-05-20T23:30:00-0700").Replace(storeBody),
		east: strings.NewReplacer("100 2 3003 052026", east, "2026-05-20T20:10:41-0600", "2026-05-21T01:15:00-0400").Replace(storeBody),
	}}
	opts := window()
	opts.MaxOrders = 1
	orders, err := newTestProvider(f).FetchOrders(context.Background(), opts)
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "bby-store-2-1-1-052126", orders[0].GetID())
}

// Opening the page has just made a request of its own.
func TestFetchOrders_PausesBeforeEveryRequest(t *testing.T) {
	f := newSite()
	p := newTestProvider(f)
	pauses := 0
	p.sleep = func(context.Context, time.Duration) error { pauses++; return nil }
	_, err := p.FetchOrders(context.Background(), window())
	require.NoError(t, err)
	assert.Equal(t, len(f.requests), pauses)
}
