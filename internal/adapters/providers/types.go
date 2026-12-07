package providers

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// OrderReferenceProvider is an optional interface implemented by provider
// orders that can format a clickable order URL or human-readable order/receipt
// reference for inclusion in Monarch transaction notes.
type OrderReferenceProvider interface {
	GetOrderReference() string
}

// OrderReference returns the trimmed order URL or receipt reference exposed by
// order, or "" when order is nil or does not implement OrderReferenceProvider.
func OrderReference(order Order) string {
	if order == nil {
		return ""
	}
	if rp, ok := order.(OrderReferenceProvider); ok {
		return strings.TrimSpace(rp.GetOrderReference())
	}
	return ""
}

// Order represents a generic order from any provider
type Order interface {
	GetID() string
	GetDate() time.Time
	GetTotal() float64    // Total amount charged
	GetSubtotal() float64 // Subtotal before tax/fees
	GetTax() float64      // Tax amount
	GetTip() float64      // Delivery tip if applicable
	GetFees() float64     // Other fees (service, delivery, etc)
	GetItems() []OrderItem
	GetProviderName() string // "Walmart", "Costco", etc.
	GetRawData() interface{} // Provider-specific data if needed
}

// ForeignOrder is an optional interface of orders that may be paid in another
// currency than the bank account's. Until WithCharge, all amounts of such an
// order are 0, so that they cannot be mistaken for the account's currency.
type ForeignOrder interface {
	Order
	// ForeignTotal returns the amount paid, such as "69.00 CAD", or "" if the
	// order needs no conversion.
	ForeignTotal() string
	// WithCharge returns the order with its amounts converted so that the total
	// is charge, the positive amount that the bank charged.
	WithCharge(charge float64) Order
}

// MerchantMatcher is an optional interface of providers that decide which
// Monarch merchant names are theirs. Without it, a merchant is the provider's
// when its name contains DisplayName, ignoring case.
type MerchantMatcher interface {
	MatchesMerchant(name string) bool
}

// NumberedOrder is an optional interface of orders whose number the bank puts
// in the charge's description, as eBay does. Such an order takes the charge
// with its own number first, and never a charge with another order's number.
type NumberedOrder interface {
	Order
	// OrderNumberPattern matches any order number of the provider, with or
	// without hyphens.
	OrderNumberPattern() *regexp.Regexp
}

// AsForeignOrder returns order as a ForeignOrder if it needs conversion.
func AsForeignOrder(order Order) (ForeignOrder, bool) {
	foreign, ok := order.(ForeignOrder)
	return foreign, ok && foreign.ForeignTotal() != ""
}

// OrderItem represents a single item in an order
type OrderItem interface {
	GetName() string
	GetPrice() float64 // Line total for this item
	GetQuantity() float64
	GetUnitPrice() float64
	GetDescription() string
	GetSKU() string
	GetCategory() string // Provider's category if available
}

// FetchOptions configures how orders are fetched
type FetchOptions struct {
	StartDate      time.Time
	EndDate        time.Time
	MaxOrders      int
	IncludeDetails bool // Whether to fetch full order details
}

// OrderProvider is the interface that all providers must implement
type OrderProvider interface {
	// Provider identification
	Name() string        // "walmart", "costco", etc.
	DisplayName() string // "Walmart", "Costco", etc.

	// Order operations
	FetchOrders(ctx context.Context, opts FetchOptions) ([]Order, error)
	GetOrderDetails(ctx context.Context, orderID string) (Order, error)

	// Provider capabilities
	SupportsDeliveryTips() bool
	SupportsRefunds() bool
	SupportsBulkFetch() bool

	// Rate limiting
	GetRateLimit() time.Duration

	// Health check
	HealthCheck(ctx context.Context) error
}
