package ebay

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"

	ebaygo "github.com/keithah/ebay-go"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// Order wraps an ebay-go OrderDetail to implement providers.Order.
type Order struct {
	detail ebaygo.OrderDetail
	// charge is what the bank charged, in cents, for an order in a foreign
	// currency. It is 0 until WithCharge.
	charge int64
}

func (o *Order) isForeign() bool { return o.detail.Currency != "USD" }

// ForeignTotal implements providers.ForeignOrder.
func (o *Order) ForeignTotal() string {
	if !o.isForeign() || o.charge != 0 {
		return ""
	}
	return o.paid()
}

func (o *Order) paid() string { return fmt.Sprintf("%.2f %s", o.detail.Charged(), o.detail.Currency) }

// WithCharge implements providers.ForeignOrder.
func (o *Order) WithCharge(charge float64) providers.Order {
	return &Order{detail: o.detail, charge: toCents(charge)}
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
func (o *Order) GetTotal() float64 { return fromCents(o.totalCents()) }

func (o *Order) totalCents() int64 {
	if o.isForeign() {
		return o.charge
	}
	return max(toCents(o.detail.Charged()), 0)
}

// GetSubtotal returns the price of the items after discounts, as divided by
// amounts. It equals the sum of the item prices.
func (o *Order) GetSubtotal() float64 {
	items, _, _ := o.amounts()
	return fromCents(items)
}

// GetTax returns the tax that is not part of GetSubtotal.
func (o *Order) GetTax() float64 {
	_, _, tax := o.amounts()
	return fromCents(tax)
}

// GetTip returns 0 because eBay orders have no tips.
func (o *Order) GetTip() float64 { return 0 }

// GetFees returns the shipping charge that is not part of GetSubtotal.
func (o *Order) GetFees() float64 {
	_, shipping, _ := o.amounts()
	return fromCents(shipping)
}

// amounts divides the charge, in cents, into items, shipping, and tax.
//
// If a discount leaves almost nothing for the items, for example because a
// coupon paid for them, the whole charge counts as items. Otherwise an item's
// category could get a split of zero.
func (o *Order) amounts() (items, shipping, tax int64) {
	// The splitter rounds tax by up to half a cent per category and settles the
	// sum on the largest split. An average price of at least 10 cents, and of at
	// least as many cents as there are items, always leaves something there.
	n := int64(len(o.detail.Items))
	items = toCents(o.detail.ItemsSubtotal) - toCents(o.detail.Discount)
	shipping, tax = toCents(o.detail.Shipping), toCents(o.detail.Tax)
	total := o.totalCents()
	if paid := o.detail.Charged(); o.isForeign() && paid > 0 {
		// Shipping and tax keep their share of the charge. The items take the
		// rest, so that the parts add up to it.
		shipping = int64(math.Round(float64(total) * o.detail.Shipping / paid))
		tax = int64(math.Round(float64(total) * o.detail.Tax / paid))
		items = total - shipping - tax
	}
	if items < n*max(n, 10) {
		return total, 0, 0
	}
	return items, shipping, tax
}

// GetItems returns the items with GetSubtotal spread over them in proportion
// to their prices, or equally if all are free. Each price is rounded down to a
// cent, and the largest item takes the remainder. An item that would get
// nothing gets a cent from the largest item, if there are enough cents.
func (o *Order) GetItems() []providers.OrderItem {
	lines := o.detail.Items
	if len(lines) == 0 {
		return nil
	}
	weights := make([]int64, len(lines))
	var gross int64
	largest := 0
	for i, line := range lines {
		weights[i] = toCents(line.LineTotal)
		gross += weights[i]
		if weights[i] > weights[largest] {
			largest = i
		}
	}
	if gross == 0 {
		for i := range weights {
			weights[i] = 1
		}
		gross = int64(len(weights))
	}

	net, _, _ := o.amounts()
	remainder := net
	items := make([]*OrderItem, len(lines))
	for i, line := range lines {
		items[i] = &OrderItem{line: line, cents: net * weights[i] / gross}
		remainder -= items[i].cents
	}
	items[largest].cents += remainder
	for _, item := range items {
		if item.cents > 0 {
			continue
		}
		richest := slices.MaxFunc(items, func(a, b *OrderItem) int { return cmp.Compare(a.cents, b.cents) })
		if richest.cents > 1 {
			richest.cents--
			item.cents++
		}
	}

	out := make([]providers.OrderItem, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

// orderNumbers matches eBay order numbers such as 12-34567-89012, which eBay
// puts in bank descriptions, with or without hyphens.
var orderNumbers = regexp.MustCompile(`\d{2}-?\d{5}-?\d{5}`)

// OrderNumberPattern implements providers.NumberedOrder.
func (o *Order) OrderNumberPattern() *regexp.Regexp { return orderNumbers }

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
	ref := "Order #" + o.detail.ID + " " + ebaygo.OrderURL(o.detail.ID)
	if o.isForeign() {
		ref += " (paid " + o.paid() + ")"
	}
	return ref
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
	_ providers.ForeignOrder           = (*Order)(nil)
	_ providers.OrderItem              = (*OrderItem)(nil)
	_ providers.OrderReferenceProvider = (*Order)(nil)
)
