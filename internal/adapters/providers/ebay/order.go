package ebay

import (
	"math"
	"net/url"
	"time"

	ebaygo "github.com/keithah/ebay-go"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// Order wraps an ebay-go OrderDetail to implement providers.Order.
type Order struct {
	detail ebaygo.OrderDetail
}

// GetID returns the eBay order number.
func (o *Order) GetID() string { return o.detail.ID }

// GetDate returns the calendar date on which the order was placed. The page
// shows no time zone, so the time of day is dropped.
func (o *Order) GetDate() time.Time {
	y, m, d := o.detail.PlacedAt.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// GetTotal returns the amount originally charged.
func (o *Order) GetTotal() float64 { return o.detail.Charged() }

// GetSubtotal returns the price of the items after discounts. It equals the
// sum of the item prices.
func (o *Order) GetSubtotal() float64 { return fromCents(o.subtotalCents()) }

func (o *Order) subtotalCents() int64 {
	return max(toCents(o.detail.ItemsSubtotal)-toCents(o.detail.Discount), 0)
}

func (o *Order) GetTax() float64 { return o.detail.Tax }

// GetTip returns 0 because eBay orders have no tips.
func (o *Order) GetTip() float64 { return 0 }

// GetFees returns the shipping charge. The part of a discount that exceeds the
// price of the items reduces it.
func (o *Order) GetFees() float64 {
	excess := max(toCents(o.detail.Discount)-toCents(o.detail.ItemsSubtotal), 0)
	return fromCents(max(toCents(o.detail.Shipping)-excess, 0))
}

// GetItems returns the items with the order's discount spread over them in
// proportion to their prices. Each price is rounded down to a cent and the
// largest item takes the remainder, so the prices add up to GetSubtotal.
func (o *Order) GetItems() []providers.OrderItem {
	lines := o.detail.Items
	if len(lines) == 0 {
		return nil
	}
	var gross int64
	largest := 0
	for i, line := range lines {
		gross += toCents(line.LineTotal)
		if line.LineTotal > lines[largest].LineTotal {
			largest = i
		}
	}

	net := o.subtotalCents()
	remainder := net
	items := make([]*OrderItem, len(lines))
	for i, line := range lines {
		items[i] = &OrderItem{line: line}
		if gross > 0 {
			items[i].cents = net * toCents(line.LineTotal) / gross
		}
		remainder -= items[i].cents
	}
	items[largest].cents += remainder

	out := make([]providers.OrderItem, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

// GetProviderName returns the provider key, matching Provider.Name() and
// categorizer rule `provider:` values.
func (o *Order) GetProviderName() string { return providerName }

// GetRawData returns the underlying ebay-go OrderDetail.
func (o *Order) GetRawData() interface{} { return o.detail }

// GetOrderReference returns the order number and a link to the order's page
// for Monarch notes.
func (o *Order) GetOrderReference() string {
	if o == nil || o.detail.ID == "" {
		return ""
	}
	return "Order #" + o.detail.ID + " https://order.ebay.com/ord/show?orderId=" + url.QueryEscape(o.detail.ID)
}

// OrderItem is one purchased listing at its price after discounts.
type OrderItem struct {
	line  ebaygo.LineItem
	cents int64
}

func (i *OrderItem) GetName() string { return i.line.Title }

// GetPrice returns the price for the whole quantity after discounts.
func (i *OrderItem) GetPrice() float64 { return fromCents(i.cents) }

func (i *OrderItem) GetQuantity() float64 { return float64(max(i.line.Quantity, 1)) }

// GetUnitPrice returns GetPrice per unit, rounded to a cent.
func (i *OrderItem) GetUnitPrice() float64 {
	return math.Round(float64(i.cents)/i.GetQuantity()) / 100
}

func (i *OrderItem) GetDescription() string { return i.line.Title }

// GetSKU returns the eBay listing ID.
func (i *OrderItem) GetSKU() string { return i.line.ListingID }

// GetCategory returns "" because the order page shows no category.
func (i *OrderItem) GetCategory() string { return "" }

func toCents(v float64) int64   { return int64(math.Round(v * 100)) }
func fromCents(c int64) float64 { return float64(c) / 100 }

var (
	_ providers.Order                  = (*Order)(nil)
	_ providers.OrderItem              = (*OrderItem)(nil)
	_ providers.OrderReferenceProvider = (*Order)(nil)
)
