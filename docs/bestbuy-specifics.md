# Best Buy provider

Syncs purchases from bestbuy.com into Monarch, splitting each transaction by category. It covers online orders and the in-store purchases linked to your account.

**Unofficial.** Best Buy publishes no API for this. The provider reads the same data as the Purchase History page, so a change to the site can break it.

## Sign in

```bash
itemize bestbuy setup
```

1. A browser window opens on the Best Buy sign-in page. It uses its own profile, not your normal one.
2. Sign in, and keep "Keep me signed in" ticked. itemize never sees your password.
3. When your purchases load, itemize checks the sign-in, saves it, and closes the window.

This needs a desktop session on macOS or Linux, with Google Chrome, Microsoft Edge, or Chromium. Windows is not supported.

Best Buy blocks clients that are not browsers, and itemize does not disguise itself as one. So after setup, **every sync and every `itemize doctor` run that includes Best Buy opens the window** (except `doctor -offline`), for a few seconds up to a few minutes. Do not close it during the run.

The sign-in is kept in `~/.itemize/bestbuy`: the browser profile, and `session.json` with the Best Buy cookies. The browser drops Best Buy's session cookie when it closes, so itemize puts it back on the next run. Keep the folder private, because it gives access to your account. Delete it to remove the sign-in.

A sign-in goes stale within 45 minutes. Best Buy then renews it by itself when the window opens, which can take about a minute. How many days this keeps working is not known yet. When it stops, the sync reports `best buy sign-in expired`; run setup again.

## Usage

```bash
itemize bestbuy -dry-run -days 14 -verbose                      # preview
itemize bestbuy -days 14                                        # apply
itemize bestbuy -dry-run -order-id BBY01-000000000000           # one online order
itemize bestbuy -dry-run -order-id bby-store-100-2-3003-010126  # one in-store purchase
itemize sync -dry-run -providers bestbuy
itemize doctor -providers bestbuy
```

```yaml
providers:
  bestbuy:
    enabled: true        # include in `itemize sync`
    rate_limit: 1s       # pause between requests
    lookback_days: 14    # `itemize sync` default; `itemize bestbuy` uses -days
    max_orders: 0        # `itemize sync` default; keeps the latest charges; 0 = no cap
    browser_path: ""     # empty = an installed Chrome, Edge, or Chromium
    owner: ""            # optional Monarch transaction owner
```

Without a `config.yaml`, `BESTBUY_LOOKBACK_DAYS` and `BESTBUY_MAX_ORDERS` apply. The key for rules and `-provider` filters is `bestbuy`.

## How orders are read

- **Dates.** Best Buy charges an online order when it invoices it, which can be over a week after the order. Orders are therefore dated by invoice. To find late charges, such as preorders, itemize looks at online orders placed up to 60 days before the window. For one that took longer, use `-order-id`.
- **Items.** Prices are after discounts and without tax. Free items, such as trial subscriptions, are left out.
- **Recycling fees.** Best Buy's in-store purchase data leaves out state recycling fees, so the charged total is read from the printed receipt. If the order is split, the fee goes to the largest category.
- **Returns.** A return is a separate entry and is skipped. The original order keeps its items and is matched to the original charge.
- **Matching.** An order is matched by amount and date to a Monarch transaction whose merchant name contains "Best Buy", ignoring case. Rename the merchant in Monarch if your bank writes it differently. Purchases on a card that is not linked to Monarch, such as a Best Buy store card, stay unmatched.

## Orders that are skipped

- Orders with nothing charged yet, and canceled orders. A later sync picks up an order once it is charged.
- Orders charged in several parts, usually one per shipment. Split these by hand.
- Orders paid with more than one method, online orders paid by gift card, and in-store purchases paid in cash.
- In-store exchanges that mix purchased and returned items.
- In-store purchases without a readable receipt, because only the receipt has the amount charged.
- Orders whose amounts do not add up exactly, and orders that are not in US dollars.

Skipped orders are not marked as processed. `-verbose` shows every reason.

## Troubleshooting

| Message | Fix |
|---|---|
| `best buy has no saved sign-in` | Run `itemize bestbuy setup`. |
| `best buy sign-in expired` | Run `itemize bestbuy setup`. |
| `the best buy browser window could not start` | Close any window left from an earlier run. Run itemize in a desktop session, not over SSH. |
| `the best buy purchases page did not load` | Try again later. |
| `best buy did not answer the browser` | Check the network connection. If other sites work, Best Buy is dropping the browser's requests, which was seen after many syncs in a short time. Wait before you try again. |
| `best buy refused the request` | Wait, then open bestbuy.com in a browser to see whether it asks for a check. |
| `best buy rate-limited the request` | Wait, or raise `rate_limit`. |
| `best buy returned data that itemize cannot read` | The site probably changed. File an issue without personal data. |
