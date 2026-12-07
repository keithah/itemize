package matcher

import (
	"regexp"
	"strings"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// feePattern recognizes a bank's separate fee for a foreign charge. Its
// description can repeat the order number.
var feePattern = regexp.MustCompile(`(?i)\bfees?\b|\bforeign trans`)

// orderNumberPattern matches orderID in a description, with or without its
// hyphens, and not as part of a longer number.
func orderNumberPattern(orderID string) *regexp.Regexp {
	number := strings.ReplaceAll(regexp.QuoteMeta(orderID), "-", "-?")
	return regexp.MustCompile(`(?i)(?:^|[^0-9a-z-])` + number + `(?:$|[^0-9a-z-])`)
}

// WithoutOtherOrderNumbers leaves out the transactions whose bank description
// or merchant name holds an order number, matched by numbers, other than
// orderID. A nil numbers keeps every transaction.
func WithoutOtherOrderNumbers(orderID string, numbers *regexp.Regexp, transactions []*monarch.Transaction) []*monarch.Transaction {
	if numbers == nil {
		return transactions
	}
	bounded := regexp.MustCompile(`(?i)(?:^|[^0-9a-z-])(` + numbers.String() + `)(?:$|[^0-9a-z-])`)
	own := orderNumberPattern(orderID)
	holdsOther := func(text string) bool {
		for _, m := range bounded.FindAllStringSubmatch(text, -1) {
			if !own.MatchString(m[1]) {
				return true
			}
		}
		return false
	}
	kept := make([]*monarch.Transaction, 0, len(transactions))
	for _, tx := range transactions {
		if tx == nil {
			continue
		}
		merchant := ""
		if tx.Merchant != nil {
			merchant = tx.Merchant.Name
		}
		if holdsOther(tx.PlaidName) || holdsOther(merchant) {
			continue
		}
		kept = append(kept, tx)
	}
	return kept
}

// FindByOrderNumber returns the unused purchases whose bank description or
// merchant name contains the order number. Amounts and dates are not compared,
// so it works for charges in another currency. Hyphens may be missing from the
// description. Bank fees are left out.
func FindByOrderNumber(orderID string, transactions []*monarch.Transaction, usedTransactionIDs map[string]bool) []*monarch.Transaction {
	if strings.Trim(orderID, "- ") == "" {
		return nil
	}
	pattern := orderNumberPattern(orderID)

	var found []*monarch.Transaction
	for _, tx := range transactions {
		if tx == nil || usedTransactionIDs[tx.ID] || tx.Amount >= 0 {
			continue
		}
		merchant := ""
		if tx.Merchant != nil {
			merchant = tx.Merchant.Name
		}
		if feePattern.MatchString(tx.PlaidName) || feePattern.MatchString(merchant) {
			continue
		}
		if pattern.MatchString(tx.PlaidName) || pattern.MatchString(merchant) {
			found = append(found, tx)
		}
	}
	return found
}
