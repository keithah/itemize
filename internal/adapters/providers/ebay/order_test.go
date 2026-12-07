package ebay

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	ebaygo "github.com/keithah/ebay-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
)

// discountedOrder has two items, a discount, shipping, and tax:
// 60.00 + 39.99 - 10.00 + 7.50 + 6.43 = 103.92.
func discountedOrder() ebaygo.OrderDetail {
	return ebaygo.OrderDetail{
		ID:       "00-00000-00001",
		PlacedAt: time.Date(2026, 3, 4, 22, 15, 0, 0, time.UTC),
		Items: []ebaygo.LineItem{
			{ListingID: "100000000001", Title: "Example Lamp", Quantity: 1, UnitPrice: 60, LineTotal: 60},
			{ListingID: "100000000002", Title: "Example Cable", Quantity: 3, UnitPrice: 13.33, LineTotal: 39.99},
		},
		ItemsSubtotal: 99.99,
		Discount:      10,
		Shipping:      7.50,
		Tax:           6.43,
		OrderTotal:    103.92,
		Currency:      "USD",
	}
}

func TestOrderFields(t *testing.T) {
	detail := discountedOrder()
	o := &Order{detail: detail}

	assert.Equal(t, "00-00000-00001", o.GetID())
	assert.Equal(t, time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC), o.GetDate())
	assert.Equal(t, 103.92, o.GetTotal())
	assert.Equal(t, 89.99, o.GetSubtotal())
	assert.Equal(t, 6.43, o.GetTax())
	assert.Equal(t, 7.50, o.GetFees())
	assert.Zero(t, o.GetTip())
	assert.Equal(t, "ebay", o.GetProviderName())
	assert.Equal(t, detail, o.GetRawData())
	assert.Equal(t, "Order #00-00000-00001 https://order.ebay.com/ord/show?orderId=00-00000-00001", providers.OrderReference(o))
	assert.Empty(t, (*Order)(nil).GetOrderReference())
	assert.Empty(t, (&Order{}).GetOrderReference())

	items := o.GetItems()
	require.Len(t, items, 2)
	// 89.99 * 39.99/99.99 rounds down to 35.99; the lamp takes the rest.
	assert.Equal(t, 54.00, items[0].GetPrice())
	assert.Equal(t, 35.99, items[1].GetPrice())
	assert.Equal(t, "Example Cable", items[1].GetName())
	assert.Equal(t, "Example Cable", items[1].GetDescription())
	assert.Equal(t, "100000000002", items[1].GetSKU())
	assert.Equal(t, 3.0, items[1].GetQuantity())
	assert.Equal(t, 12.00, items[1].GetUnitPrice())
	assert.Empty(t, items[1].GetCategory())
}

func TestItemPricesAddUpToSubtotal(t *testing.T) {
	tests := []struct {
		name               string
		lines              []float64
		subtotal, discount float64
		shipping           float64
		want               []float64
		wantFees           float64
	}{
		{name: "no discount", lines: []float64{19.99, 0.01, 5}, subtotal: 25, want: []float64{19.99, 0.01, 5}},
		{name: "remainder goes to largest", lines: []float64{10, 10.01, 10}, subtotal: 30.01, discount: 1, want: []float64{9.66, 9.69, 9.66}},
		{name: "page subtotal one cent off", lines: []float64{5, 10}, subtotal: 15.01, want: []float64{5, 10.01}},
		{name: "discount near the full price", lines: []float64{0.01, 0.01, 0.01}, subtotal: 0.03, discount: 0.02, want: []float64{0.01, 0, 0}},
		{name: "too cheap to share takes shipping", lines: []float64{0.01, 0.01, 0.01}, subtotal: 0.03, discount: 0.02, shipping: 4, want: []float64{1.35, 1.33, 1.33}},
		{name: "free gift gets a cent", lines: []float64{10, 0}, subtotal: 10, shipping: 4, want: []float64{9.99, 0.01}, wantFees: 4},
		{name: "cheap item rounds up to a cent", lines: []float64{100, 0.01}, subtotal: 100.01, discount: 50, want: []float64{50, 0.01}},
		{name: "items free", lines: []float64{5, 10}, subtotal: 15, discount: 15, shipping: 4, want: []float64{1.33, 2.67}},
		{name: "discount also covers shipping", lines: []float64{5, 10}, subtotal: 15, discount: 17, shipping: 4, want: []float64{0.66, 1.34}},
		{name: "items priced at zero", lines: []float64{0, 0}, shipping: 4, want: []float64{2, 2}},
		{name: "one free item", lines: []float64{10}, subtotal: 10, discount: 10, shipping: 4, want: []float64{4}},
		{name: "no items"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := ebaygo.OrderDetail{Currency: "USD", ItemsSubtotal: tt.subtotal, Discount: tt.discount, Shipping: tt.shipping}
			for _, total := range tt.lines {
				d.Items = append(d.Items, ebaygo.LineItem{Quantity: 1, LineTotal: total})
			}
			d.OrderTotal = fromCents(max(toCents(d.ItemsSubtotal)-toCents(d.Discount)+toCents(d.Shipping), 0))
			o := &Order{detail: d}

			var got []float64
			var sum int64
			for _, item := range o.GetItems() {
				got = append(got, item.GetPrice())
				sum += toCents(item.GetPrice())
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, toCents(o.GetSubtotal()), sum)
			assert.Equal(t, tt.wantFees, o.GetFees())
		})
	}
}

// twoCategories puts each item in its own category without an LLM.
type twoCategories struct{}

func (twoCategories) CategorizeItems(_ context.Context, items []categorizer.Item, categories []categorizer.Category) (*categorizer.CategorizationResult, error) {
	result := &categorizer.CategorizationResult{}
	for i, item := range items {
		result.Categorizations = append(result.Categorizations, categorizer.ItemCategorization{
			ItemName: item.Name, CategoryID: categories[i].ID, CategoryName: categories[i].Name,
		})
	}
	return result, nil
}

func TestDiscountedOrderSplitsToChargedTotal(t *testing.T) {
	order := &Order{detail: discountedOrder()}
	categories := []categorizer.Category{{ID: "home", Name: "Home"}, {ID: "tech", Name: "Electronics"}}

	result, err := splitter.NewSplitter(twoCategories{}).SplitOrder(
		context.Background(), order, &monarch.Transaction{ID: "t1", Amount: -order.GetTotal()}, categories, nil)
	require.NoError(t, err)
	require.Len(t, result.Splits, 2)

	home, tech := result.Splits[0], result.Splits[1]
	assert.Equal(t, int64(-10392), toCents(home.Amount)+toCents(tech.Amount))
	// Tax is proportional: 35.99 * (1 + 6.43/89.99) = 38.56. The splitter does
	// not read GetFees, so shipping lands on the largest split with the
	// rounding difference: 54.00 + 3.86 + 7.50 = 65.36.
	assert.Equal(t, -38.56, tech.Amount)
	assert.Equal(t, -65.36, home.Amount)
	assert.Contains(t, home.Notes, "Example Lamp $54.00")
	assert.Contains(t, home.Notes, "Order #00-00000-00001 https://order.ebay.com/")
}

// TestRandomOrdersSplitCleanly gives every item its own category.
func TestRandomOrdersSplitCleanly(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- reproducible test data
	categories := make([]categorizer.Category, 8)
	for i := range categories {
		categories[i] = categorizer.Category{ID: fmt.Sprint(i), Name: fmt.Sprint(i)}
	}
	checked := 0
	for range 50_000 {
		d := discountedOrder()
		d.Items = make([]ebaygo.LineItem, 2+rng.IntN(7))
		scale := []int64{30, 500, 20_000}[rng.IntN(3)]
		var subtotal int64
		for i := range d.Items {
			cents := rng.Int64N(scale)
			d.Items[i] = ebaygo.LineItem{Title: "Example", Quantity: 1, LineTotal: fromCents(cents)}
			subtotal += cents
		}
		shipping, tax := rng.Int64N(scale), rng.Int64N(subtotal/8+2)
		discount := []int64{0, rng.Int64N(subtotal + 1), rng.Int64N(subtotal + shipping + tax + 1)}[rng.IntN(3)]
		d.ItemsSubtotal, d.Discount, d.Shipping, d.Tax = fromCents(subtotal), fromCents(discount), fromCents(shipping), fromCents(tax)
		// The order page may be a cent off.
		d.OrderTotal = fromCents(subtotal - discount + shipping + tax + rng.Int64N(3) - 1)
		if checkOrder(d) != nil {
			continue
		}
		checked++
		order := &Order{detail: d}
		if rng.IntN(2) == 0 {
			d.Currency = "EUR"
			charge := max(d.Charged()*(0.5+rng.Float64()), fromCents(int64(len(d.Items))))
			order = (&Order{detail: d}).WithCharge(fromCents(toCents(charge))).(*Order)
		}

		var prices int64
		for _, item := range order.GetItems() {
			prices += toCents(item.GetPrice())
		}
		require.Equal(t, toCents(order.GetSubtotal()), prices, "%+v", d)
		result, err := splitter.NewSplitter(twoCategories{}).SplitOrder(
			context.Background(), order, &monarch.Transaction{ID: "t1", Amount: -order.GetTotal()}, categories, nil)
		require.NoError(t, err)
		require.Len(t, result.Splits, len(d.Items))
		var sum int64
		for _, split := range result.Splits {
			require.Negative(t, toCents(split.Amount), "%+v", d)
			sum += toCents(split.Amount)
		}
		require.Equal(t, -toCents(order.GetTotal()), sum, "%+v", d)
	}
	assert.Greater(t, checked, 40_000)
}

func TestManyCheapItemsSplitCleanly(t *testing.T) {
	d := discountedOrder()
	d.Items = make([]ebaygo.LineItem, 22)
	categories := make([]categorizer.Category, len(d.Items))
	for i := range d.Items {
		d.Items[i] = ebaygo.LineItem{Title: "Example", Quantity: 1, LineTotal: 0.10}
		categories[i] = categorizer.Category{ID: fmt.Sprint(i), Name: fmt.Sprint(i)}
	}
	d.ItemsSubtotal, d.Discount, d.Shipping, d.Tax, d.OrderTotal = 2.20, 0, 0, 0.11, 2.30
	order := &Order{detail: d}
	result, err := splitter.NewSplitter(twoCategories{}).SplitOrder(
		context.Background(), order, &monarch.Transaction{ID: "t1", Amount: -order.GetTotal()}, categories, nil)
	require.NoError(t, err)
	require.Len(t, result.Splits, len(d.Items))
	for _, split := range result.Splits {
		assert.Negative(t, toCents(split.Amount))
	}
}

// Monarch may reject a split of zero, so every category needs an amount.
func TestFreeItemsDoNotMakeZeroSplits(t *testing.T) {
	tests := []struct {
		name   string
		lines  [2]float64
		change func(*ebaygo.OrderDetail)
	}{
		{"coupon covers the items", [2]float64{5, 5}, func(d *ebaygo.OrderDetail) { d.Discount, d.Shipping = 10, 6 }},
		{"only tax is charged", [2]float64{5, 5}, func(d *ebaygo.OrderDetail) { d.Discount, d.Tax = 10, 0.80 }},
		{"coupon covers the items, shipping and tax charged", [2]float64{5, 5}, func(d *ebaygo.OrderDetail) { d.Discount, d.Shipping, d.Tax = 10, 6, 0.48 }},
		{"discount reduces tax", [2]float64{5, 5}, func(d *ebaygo.OrderDetail) { d.Discount, d.Tax = 10.40, 0.80 }},
		{"free gift", [2]float64{10, 0}, func(d *ebaygo.OrderDetail) { d.Tax = 0.83 }},
	}
	categories := []categorizer.Category{{ID: "home", Name: "Home"}, {ID: "tech", Name: "Electronics"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := discountedOrder()
			d.Items[0].LineTotal, d.Items[1].LineTotal = tt.lines[0], tt.lines[1]
			d.ItemsSubtotal, d.Discount, d.Shipping, d.Tax = 10, 0, 0, 0
			tt.change(&d)
			d.OrderTotal = fromCents(toCents(d.ItemsSubtotal) - toCents(d.Discount) + toCents(d.Shipping) + toCents(d.Tax))
			order := &Order{detail: d}
			assert.Equal(t, toCents(order.GetTotal()), toCents(order.GetSubtotal())+toCents(order.GetFees())+toCents(order.GetTax()))

			result, err := splitter.NewSplitter(twoCategories{}).SplitOrder(
				context.Background(), order, &monarch.Transaction{ID: "t1", Amount: -order.GetTotal()}, categories, nil)
			require.NoError(t, err)
			require.Len(t, result.Splits, 2)
			var sum int64
			for _, split := range result.Splits {
				assert.Negative(t, toCents(split.Amount))
				sum += toCents(split.Amount)
			}
			assert.Equal(t, -toCents(order.GetTotal()), sum)
		})
	}
}

func TestForeignOrder(t *testing.T) {
	d := discountedOrder()
	d.Currency = "CAD"
	foreign, ok := providers.AsForeignOrder(&Order{detail: d})
	require.True(t, ok)
	assert.Equal(t, "103.92 CAD", foreign.ForeignTotal())

	// Canadian amounts must not pass for dollars before the charge is known.
	assert.Zero(t, foreign.GetTotal())
	assert.Zero(t, foreign.GetSubtotal())
	assert.Zero(t, foreign.GetTax())
	assert.Zero(t, foreign.GetFees())
	for _, item := range foreign.GetItems() {
		assert.Zero(t, item.GetPrice())
		assert.Zero(t, item.GetUnitPrice())
	}

	// 75.00 / 103.92 = 0.7217 US dollars per Canadian dollar.
	order := foreign.WithCharge(75)
	_, ok = providers.AsForeignOrder(order)
	assert.False(t, ok, "a converted order needs no conversion")
	assert.Equal(t, 75.00, order.GetTotal())
	assert.Equal(t, 4.64, order.GetTax())
	assert.Equal(t, 5.41, order.GetFees())
	assert.Equal(t, 64.95, order.GetSubtotal())
	items := order.GetItems()
	require.Len(t, items, 2)
	assert.Equal(t, 38.98, items[0].GetPrice())
	assert.Equal(t, 25.97, items[1].GetPrice())
	assert.True(t, strings.HasSuffix(providers.OrderReference(order), "orderId=00-00000-00001 (paid 103.92 CAD)"))
	assert.Zero(t, foreign.GetTotal(), "conversion does not change the original")

	_, ok = providers.AsForeignOrder(&Order{detail: discountedOrder()})
	assert.False(t, ok)
}

func TestOrderNumberPattern(t *testing.T) {
	var numbered providers.NumberedOrder = &Order{detail: discountedOrder()}
	pattern := numbered.OrderNumberPattern()
	for _, s := range []string{"eBay O*12-34567-89012", "EBAY O*123456789012 SAN JOSE"} {
		assert.True(t, pattern.MatchString(s), s)
	}
	for _, s := range []string{"EBAY INC", "eBay O*12-34567-8901", "EBAY 12345-67890"} {
		assert.False(t, pattern.MatchString(s), s)
	}
}
