package bestbuy

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// storeIDPrefix marks an in-store purchase. The rest of the ID is Best Buy's
// purchase key (store, register, transaction, MMDDYY) with dashes for spaces.
const storeIDPrefix = "bby-store-"

var (
	onlineIDPattern = regexp.MustCompile(`^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*$`)
	storeKeyPattern = regexp.MustCompile(`^\d+ \d+ \d+ \d{6}$`)
	cardPattern     = regexp.MustCompile(`^\*+\d{4}$`) // on a receipt
)

// skipError explains why an order is not synced although Best Buy's answer was
// understood: it has no single card charge that equals its total.
type skipError struct{ reason string }

func (e *skipError) Error() string { return e.reason }

var (
	errNotCharged = &skipError{"nothing has been charged for it yet, or it was canceled"}
	errGiftCard   = &skipError{"it was paid by gift card"}
	errTenders    = &skipError{"it was paid with more than one payment method; split it by hand"}
	errCharges    = &skipError{"it was charged in several parts; split it by hand"}
	errReturn     = &skipError{"it is a return"}
	errExchange   = &skipError{"it mixes purchased and returned items; split it by hand"}
	errCurrency   = &skipError{"it is not in US dollars"}
	errReceipt    = &skipError{"its receipt cannot be read, so the amount charged is not known"}
	errCash       = &skipError{"it was paid in cash, at least in part"}
)

var errAmounts = errors.New("the order's amounts do not add up")

// Order is one Best Buy charge: an online order or an in-store purchase.
// Amounts are in cents.
type Order struct {
	id        string
	reference string
	date      time.Time // calendar day at midnight UTC, like Monarch's dates
	total     int64
	tax       int64
	fees      int64 // shipping online, state recycling fees in stores
	items     []*OrderItem
}

// OrderItem is one line of an order.
type OrderItem struct {
	name     string
	sku      string
	quantity float64
	price    int64
}

var (
	_ providers.Order                  = (*Order)(nil)
	_ providers.OrderReferenceProvider = (*Order)(nil)
	_ providers.OrderItem              = (*OrderItem)(nil)
)

// GetID returns the dedup key.
func (o *Order) GetID() string { return o.id }

// GetDate returns the day of the charge. For an online order that is the
// invoice date, which can be over a week after the order was placed.
func (o *Order) GetDate() time.Time { return o.date }

// GetTotal returns the original charge. Later returns do not change it.
func (o *Order) GetTotal() float64 { return dollars(o.total) }

// GetSubtotal returns the total without tax and fees.
func (o *Order) GetSubtotal() float64 { return dollars(o.total - o.tax - o.fees) }

// GetTax returns the sales tax.
func (o *Order) GetTax() float64 { return dollars(o.tax) }

// GetTip returns 0: Best Buy has no tips.
func (o *Order) GetTip() float64 { return 0 }

// GetFees returns the shipping cost or the recycling fees.
func (o *Order) GetFees() float64 { return dollars(o.fees) }

// GetItems returns the lines that cost money.
func (o *Order) GetItems() []providers.OrderItem {
	items := make([]providers.OrderItem, len(o.items))
	for i, item := range o.items {
		items[i] = item
	}
	return items
}

// GetProviderName returns the provider key, as in Provider.Name.
func (o *Order) GetProviderName() string { return "bestbuy" }

// GetRawData returns nil: Best Buy's answer holds addresses and card details,
// which are not kept.
func (o *Order) GetRawData() interface{} { return nil }

// GetOrderReference returns the order or receipt number for Monarch notes.
func (o *Order) GetOrderReference() string { return o.reference }

// GetName returns the product name.
func (i *OrderItem) GetName() string { return i.name }

// GetPrice returns the line total after discounts, without tax and shipping.
func (i *OrderItem) GetPrice() float64 { return dollars(i.price) }

// GetQuantity returns the number of units.
func (i *OrderItem) GetQuantity() float64 { return i.quantity }

// GetUnitPrice returns the price paid per unit.
func (i *OrderItem) GetUnitPrice() float64 { return i.GetPrice() / i.quantity }

// GetDescription returns the product name.
func (i *OrderItem) GetDescription() string { return i.name }

// GetSKU returns Best Buy's SKU.
func (i *OrderItem) GetSKU() string { return i.sku }

// GetCategory returns "": Best Buy does not report one.
func (i *OrderItem) GetCategory() string { return "" }

// finish adds the lines and checks that the order is a plain purchase whose
// amounts add up exactly.
func (o *Order) finish(items []OrderItem) (*Order, error) {
	sum := o.tax + o.fees
	for _, item := range items {
		sum += item.price
		if item.price < 0 {
			return nil, errExchange
		}
		if item.price == 0 {
			continue // a free trial or gift
		}
		item.name = strings.Join(strings.Fields(html.UnescapeString(item.name)), " ")
		if item.name == "" {
			return nil, fmt.Errorf("%w: an item has no name", errUnexpected)
		}
		if item.quantity <= 0 {
			item.quantity = 1
		}
		o.items = append(o.items, &item)
	}
	if sum != o.total || len(o.items) == 0 {
		return nil, errAmounts
	}
	return o, nil
}

// parseOnlineOrder reads the answer of the order-details API. Only the fields
// listed here are decoded.
func parseOnlineOrder(id, body string) (*Order, error) {
	var data struct {
		Order *struct {
			UserOrderID string `json:"userOrderId"`
			Price       *struct {
				OrderTotal    *float64 `json:"orderTotal"`
				TotalTax      float64  `json:"totalTax"`
				ShippingTotal float64  `json:"shippingTotal"`
				Currency      string   `json:"currency"`
			} `json:"price"`
			Payments []struct {
				Type     string `json:"type"`
				IsActive bool   `json:"isActive"`
			} `json:"payments"`
			Invoices []struct {
				Date  string      `json:"invoiceDate"`
				Total json.Number `json:"invoiceTotal"`
			} `json:"invoices"`
			Items []struct {
				SKU      string  `json:"sku"`
				Quantity float64 `json:"quantity"`
				Price    struct {
					ItemTotal float64 `json:"itemTotal"`
					Tax       float64 `json:"totalTax"`
					Shipping  float64 `json:"totalShippingPrice"`
				} `json:"price"`
				Metadata struct {
					Catalog struct {
						Names struct {
							Display string `json:"display"`
						} `json:"names"`
					} `json:"catalog"`
				} `json:"metadata"`
			} `json:"items"`
		} `json:"order"`
	}
	// The decoder's error can quote the body, so it is not passed on.
	if json.Unmarshal([]byte(body), &data) != nil || data.Order == nil || data.Order.Price == nil ||
		data.Order.Price.OrderTotal == nil || data.Order.UserOrderID != id {
		return nil, errUnexpected
	}
	src := data.Order
	if src.Price.Currency != "USD" {
		return nil, errCurrency
	}
	order := &Order{
		id:        id,
		reference: "Order #" + id,
		total:     cents(*src.Price.OrderTotal),
		tax:       cents(src.Price.TotalTax),
		fees:      cents(src.Price.ShippingTotal),
	}

	// Best Buy charges when it invoices, once per shipment.
	var invoiced int64
	var paidInvoices int
	for _, invoice := range src.Invoices {
		amount, err := invoice.Total.Float64()
		if err != nil {
			return nil, errUnexpected
		}
		if cents(amount) <= 0 {
			continue
		}
		paidInvoices++
		invoiced += cents(amount)
		if order.date, err = time.Parse("20060102", invoice.Date); err != nil {
			return nil, errUnexpected
		}
	}
	switch {
	case order.total <= 0 || paidInvoices == 0:
		return nil, errNotCharged
	case paidInvoices > 1 || invoiced < order.total:
		return nil, errCharges
	case invoiced != order.total:
		return nil, errAmounts
	}

	var active []string
	for _, payment := range src.Payments {
		if payment.IsActive {
			active = append(active, strings.ToLower(payment.Type))
		}
	}
	switch {
	case len(active) > 1:
		return nil, errTenders
	case len(active) == 1 && strings.Contains(active[0], "gift"):
		return nil, errGiftCard
	}

	items := make([]OrderItem, 0, len(src.Items))
	for _, item := range src.Items {
		items = append(items, OrderItem{
			name:     item.Metadata.Catalog.Names.Display,
			sku:      item.SKU,
			quantity: item.Quantity,
			price:    cents(item.Price.ItemTotal) - cents(item.Price.Tax) - cents(item.Price.Shipping),
		})
	}
	return order.finish(items)
}

// purchaseMarker precedes the purchase in the in-store details page.
const purchaseMarker = `"detail":{"purchase":`

// parseStorePurchase reads the JSON embedded in the in-store details page.
func parseStorePurchase(key, page string) (*Order, error) {
	_, rest, found := strings.Cut(page, purchaseMarker)
	if !found {
		return nil, errUnexpected
	}
	var src struct {
		Key       string   `json:"purchaseKey"`
		Purchased string   `json:"purchasedDate"`
		Total     *float64 `json:"total"`
		Tax       float64  `json:"salesTax"`
		Receipt   string   `json:"receiptData"` // the printed receipt, in base64
		Items     []struct {
			Quantity float64 `json:"quantity"`
			Amount   float64 `json:"extendedAmount"`
			SKU      struct {
				ID          string `json:"id"`
				Description string `json:"description"`
				Brand       string `json:"brand"`
				Model       string `json:"modelNumber"`
			} `json:"sku"`
		} `json:"items"`
	}
	if json.NewDecoder(strings.NewReader(rest)).Decode(&src) != nil || src.Key != key || src.Total == nil {
		return nil, errUnexpected
	}
	purchased, err := time.Parse("2006-01-02T15:04:05-0700", src.Purchased)
	if err != nil {
		return nil, errUnexpected
	}
	order := &Order{
		id:        storeID(key),
		reference: "Receipt: " + key,
		date:      calendarDay(purchased),
		total:     cents(*src.Total),
		tax:       cents(src.Tax),
	}
	switch {
	case order.total < 0:
		return nil, errReturn
	case order.total == 0:
		return nil, errNotCharged
	}
	receipt := receiptLines(src.Receipt)
	charged, err := receiptPayment(receipt)
	if err != nil {
		return nil, err
	}
	// The purchase data leaves out recycling fees, also from its total.
	order.fees = charged - order.total
	order.total = charged
	if order.fees < 0 {
		return nil, errAmounts
	}
	items := make([]OrderItem, 0, len(src.Items))
	for _, item := range src.Items {
		name := item.SKU.Description
		if name == "" {
			// Small items, such as drinks, are named only on the receipt.
			name = receiptName(receipt, item.SKU.ID)
			if name == "" {
				name = item.SKU.Model
			}
			name = item.SKU.Brand + " " + name
		}
		items = append(items, OrderItem{
			name:     name,
			sku:      item.SKU.ID,
			quantity: item.Quantity,
			price:    cents(item.Amount),
		})
	}
	return order.finish(items)
}

// receiptLines decodes the printed receipt. It returns nil if it is unreadable.
func receiptLines(receipt string) []string {
	text, err := base64.StdEncoding.DecodeString(receipt)
	if err != nil {
		return nil
	}
	return strings.Split(strings.ToValidUTF8(string(text), ""), "\n")
}

// receiptPayment returns the receipt's total in cents. It fails if there is none,
// or if a payment listed below the total is cash or a card that paid only a
// part. A card's line is "****1111 USD$ 10.00", with more words in some cases.
func receiptPayment(lines []string) (total int64, err error) {
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseFloat(strings.ReplaceAll(fields[len(fields)-1], ",", ""), 64)
		if err != nil {
			continue
		}
		amount := cents(value)
		switch {
		case total == 0:
			if fields[0] == "Total" && len(fields) == 2 {
				total = amount
			}
		case fields[0] == "CASH" && len(fields) == 2:
			return 0, errCash
		case cardPattern.MatchString(fields[0]) && amount < total:
			return 0, errTenders
		}
	}
	if total == 0 {
		return 0, errReceipt
	}
	return total, nil
}

// receiptName returns the line below the one that starts with the SKU, or "".
func receiptName(lines []string, sku string) string {
	for i, line := range lines {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == sku && i+1 < len(lines) {
			return strings.TrimSpace(lines[i+1])
		}
	}
	return ""
}

func storeID(key string) string { return storeIDPrefix + strings.ReplaceAll(key, " ", "-") }

// calendarDay returns t's own calendar day at midnight UTC.
func calendarDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func cents(amount float64) int64 { return int64(math.Round(amount * 100)) }

func dollars(amount int64) float64 { return float64(amount) / 100 }
