# eBay provider

Syncs purchases from ebay.com into Monarch, splitting each transaction by category. It uses [`github.com/keithah/ebay-go`](https://github.com/keithah/ebay-go), which signs in through a browser and reads your purchase history and order pages with its cookies. It covers purchases only, not sales.

**Unofficial, and at your own risk.** The provider reads the same pages your browser does, so a change to them can break it. It does not use eBay's official buyer Order API, which requires a developer account and keys and does not return the listing title of every purchased item. eBay's `robots.txt` prohibits automated access without permission. eBay could challenge your account with a bot check or restrict it.

## Sign in

```bash
itemize ebay setup
```

This works on macOS and Linux with Google Chrome, Microsoft Edge, or Chromium installed. For Windows, see [Create the cookie file by hand](#create-the-cookie-file-by-hand).

1. itemize opens a browser window on your eBay purchases page. The window uses its own profile in `~/.itemize/ebay/browser-profile`, not your normal browser profile. For a browser from a Linux Snap, such as Ubuntu's Chromium, the profile is in `~/snap/<name>/common/ebay-go-profile`, because a Snap cannot open hidden folders in your home directory.
2. Sign in there, and tick "Stay signed in" if eBay offers it. If eBay shows a CAPTCHA, complete it. You sign in on eBay's own page, and itemize never sees your password.
3. When your purchases load, itemize copies the window's eBay cookies, checks them with one request to eBay, saves them to `~/.ebay-api/cookies.json`, and closes the window.

Setup stops after 10 minutes, when you close the window, or when you press Ctrl-C. If it fails, an existing cookie file stays as it was.

**Sign in again** by running the same command when a sync or `itemize doctor` reports that the sign-in expired. How long a sign-in lasts is not known yet.

**Keep both locations private.** The cookie file and the browser profile each give access to your eBay account. itemize updates the cookie file when eBay sends new cookies. To remove the sign-in from this computer, delete both.

**Use a different cookie file** with `-cookie-file`, `providers.ebay.cookie_file`, or `EBAY_COOKIE_FILE`, in that order of precedence. A leading `~/` means your home directory. If you pass `-cookie-file` to setup, also pass it to `itemize ebay`, or set one of the other two.

**Use a different browser** with `-browser <path>`. It must be based on Chromium. On macOS, name the program inside the app, for example `-browser "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"`.

### Create the cookie file by hand

`itemize ebay setup` does not support Windows. There, sign in to ebay.com in a browser and save its cookies for `ebay.com` and its subdomains as a JSON array in the cookie file. That is `%USERPROFILE%\.ebay-api\cookies.json`, unless you chose a different cookie file with `-cookie-file`, `providers.ebay.cookie_file`, or `EBAY_COOKIE_FILE`; then save it at that path, so the next sync reads it:

```json
[
  {
    "name": "example",
    "value": "the cookie's value",
    "domain": ".ebay.com",
    "path": "/",
    "expires": 0,
    "secure": true,
    "httpOnly": true
  }
]
```

- `name` and `value` are required. Copy the value exactly.
- `domain` defaults to `.ebay.com`, and `path` to `/`.
- `expires` is in Unix seconds. Use `0` for session cookies, and include those cookies, because eBay needs them.
- Include `HttpOnly` cookies. Scripts in the page, such as `document.cookie`, cannot read them, but the browser's developer tools list them under **Application > Cookies**.

Then run `itemize doctor -providers ebay` to check the file. `doctor` reads only `providers.ebay.cookie_file` and `EBAY_COOKIE_FILE`, so if you chose the path with `-cookie-file`, check it with `itemize ebay -dry-run -cookie-file <path>` instead.

Until the cookie file exists, `itemize sync` and `itemize doctor` skip eBay as not configured.

## Usage

```bash
itemize ebay -dry-run -days 14 -verbose            # preview
itemize ebay -days 14                              # apply
itemize ebay -days 14 -max 5                       # cap at 5 orders
itemize ebay -dry-run -order-id 00-00000-00001     # one order
itemize sync -dry-run -providers ebay              # via the multi-provider runner
itemize doctor -providers ebay                     # check the cookie file and sign-in
```

eBay also works with `POST /api/sync` (`"provider": "ebay"`) under `itemize serve`, and with `itemize owners set ebay <owner>`. The key for categorization rules and `-provider` filters is `ebay`.

Config via `config.yaml`:

```yaml
providers:
  ebay:
    enabled: true        # include in `itemize sync`
    rate_limit: 2s       # pause between order-detail requests
    lookback_days: 14    # `itemize sync` default; `itemize ebay` uses -days
    max_orders: 0        # `itemize sync` default; 0 = no cap
    cookie_file: ""      # empty = ~/.ebay-api/cookies.json
    owner: ""            # optional Monarch transaction owner
```

Or env vars: `EBAY_COOKIE_FILE` (used when `cookie_file` is empty), and, when there is no `config.yaml`, `EBAY_LOOKBACK_DAYS` and `EBAY_MAX_ORDERS`.

## How it works

1. itemize lists the purchases in the lookback window, then loads one order page for each. Only the order page has the tax, shipping, discounts, and the amount charged.
2. A discount is spread over the items in proportion to their prices. If an order is split, its shipping cost goes to the largest category. If a discount pays for the items, the shipping and tax that you still paid are divided between them instead. A free item in a paid order counts as one cent, so that no category gets a split of zero.
3. The order is matched by amount and date to a Monarch transaction whose merchant name has "eBay" as a whole word, ignoring case, so "Offer:eBay" counts and "Dothebay More" does not. If your bank's name for the merchant does not, rename it in Monarch. When the bank description has an order number, such as `eBay O*12-34567-89012`, a charge with the order's own number is taken first, and a charge with another order's number is never taken.

## Orders in other currencies

The amount that your bank charges for a foreign order depends on its exchange rate, so itemize does not match these orders by amount. It looks for the order number, which eBay puts in the bank description, as in `eBay O*12-34567-89012`. As for other orders, the merchant name in Monarch must have the word "eBay".

- itemize converts the order at the rate that follows from the bank's charge. The splits add up to that charge, and the note shows the original amount, such as `(paid 103.92 CAD)`.
- A charge that is still pending is left for a later sync, because the bank can still change its amount.
- If your bank's description has no complete order number, if several charges have the same one, or if the charge is less than a cent per item, the order stays in `itemize unmatched`. Split it by hand.
- A separate foreign transaction fee from your bank is not part of the order, so itemize leaves it alone. It recognizes the fee by words such as "fee" or "foreign transaction" in its description. If your bank puts such words in the description of the charge itself, the order stays in `itemize unmatched`.
- Until the charge is found, the order's amount is shown as unknown, and as `0` in JSON output.

This has been tested with made-up foreign orders, not yet with a real foreign charge.

## Orders that are skipped

- **Refunded and partly refunded orders.** Split a partly refunded order by hand.
- **Orders whose amounts do not add up**, for example because of a gift card line that itemize does not recognize. These are skipped with a warning.
- **Orders that cost less than a cent per item.**
- **Orders with amounts that itemize cannot read**, such as `1.234,56 €`. Amounts such as `EUR 12.34` and `C $12.34` work.
- **Canceled orders** and orders with nothing charged.

An order page that itemize cannot read is also skipped with a warning. The sync fails instead when eBay seems to block the session or to have changed its pages:

- Three orders in a row could not be read.
- The last order could not be read, and eBay then rejects a request for the purchase list.
- No order in the window can be used, and at least one could not be read.
- The window has two or more orders, and eBay cannot find any of them.

Skipped orders are not marked as processed. Use `-verbose` to see every reason.

## Daily limit

eBay limits order pages to roughly a few hundred a day. Another project reported this number; it has not been verified here. Each order in the lookback window uses one page on every run, including orders that are already processed and dry runs, so avoid long windows on a schedule. When eBay reports the limit, the sync stops and you can try again the next day.

## Troubleshooting

If you sync with `-cookie-file <path>`, pass the same option to `itemize ebay setup`.

| Message | Fix |
|---|---|
| `found no Google Chrome, Microsoft Edge, or Chromium` | Install one, or pass `-browser <path>`. |
| `the browser exited before sign-in could start` | Close any window left from an earlier setup. Run setup in a desktop session, not over SSH. |
| `ebay cookie file not found` | Run `itemize ebay setup`. On Windows, [create the cookie file by hand](#create-the-cookie-file-by-hand). |
| `ebay cookie file is empty or invalid` | Run `itemize ebay setup`. On Windows, [create the cookie file by hand](#create-the-cookie-file-by-hand). |
| `ebay sign-in expired` | Run `itemize ebay setup`. On Windows, [create the cookie file by hand](#create-the-cookie-file-by-hand). |
| `ebay asked for a bot check` | Open ebay.com in a browser and complete the check, then run `itemize ebay setup`. On Windows, [create the cookie file by hand](#create-the-cookie-file-by-hand). |
| `ebay daily page limit reached` | Try again tomorrow with a shorter `-days` window or a `-max` cap. |
| `ebay rate-limited the request` | Wait, or raise `providers.ebay.rate_limit`. |
| `ebay returned data that itemize cannot read` | eBay probably changed the page. File an issue without personal data. |
| `could not read 3 ebay orders in a row` | Open an order on ebay.com in a browser and complete any check that eBay shows. If orders look normal there, file an issue without personal data. |
| `the order's amounts do not add up` | Split the order by hand. If it affects every order, file an issue without personal data. |
