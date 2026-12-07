package ebay

import (
	"context"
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
		{name: "items free", lines: []float64{5, 10}, subtotal: 15, discount: 15, shipping: 4, want: []float64{0, 0}, wantFees: 4},
		{name: "discount also covers shipping", lines: []float64{5, 10}, subtotal: 15, discount: 17, shipping: 4, want: []float64{0, 0}, wantFees: 2},
		{name: "items priced at zero", lines: []float64{0, 0}, shipping: 4, want: []float64{0, 0}, wantFees: 4},
		{name: "no items"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := ebaygo.OrderDetail{ItemsSubtotal: tt.subtotal, Discount: tt.discount, Shipping: tt.shipping}
			for _, total := range tt.lines {
				d.Items = append(d.Items, ebaygo.LineItem{Quantity: 1, LineTotal: total})
			}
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
