package matcher

import (
	"regexp"
	"strings"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// feePattern recognizes a bank's separate fee for a foreign charge. Its
// description can repeat the order number.
var feePattern = regexp.MustCompile(`(?i)\bfees?\b|\bforeign trans`)

// FindByOrderNumber returns the unused purchases whose bank description or
// merchant name contains the order number. Amounts and dates are not compared,
// so it works for charges in another currency. Hyphens may be missing from the
// description. Bank fees are left out.
func FindByOrderNumber(orderID string, transactions []*monarch.Transaction, usedTransactionIDs map[string]bool) []*monarch.Transaction {
	if strings.Trim(orderID, "- ") == "" {
		return nil
	}
	number := strings.ReplaceAll(regexp.QuoteMeta(orderID), "-", "-?")
	pattern := regexp.MustCompile(`(?i)(?:^|[^0-9a-z-])` + number + `(?:$|[^0-9a-z-])`)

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
