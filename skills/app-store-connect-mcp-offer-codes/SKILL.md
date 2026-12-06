---
name: app-store-connect-mcp-offer-codes
description: Use when someone wants free lifetime Pro unlock codes for a one-time App Store purchase, free or discounted subscription offer codes, a shareable redemption link, or sandbox codes to test redemption.
---

# Give out App Store offer codes

For “Pro forever”, use a free offer on a **non-consumable**. A subscription offer only discounts the selected billing periods. Use Apple's offer codes, not custom license keys to unlock digital features ([App Review Guideline 3.1.1](https://developer.apple.com/app-store/review/guidelines/#in-app-purchase)).

1. `iap_list` with `app`. Match `product_id` and verify `NON_CONSUMABLE`. Use `offers_list` with the app and product ID to find an existing free campaign. Do not change the product's regular price.
2. If needed, preview `offers_create` with `app`, `product_id`, `kind: "offer_code"`, `name: "Pro forever gift"`, `free: true`. This covers available territories. Check eligibility and territories: an offer cannot be edited. For a subscription, start with `subscriptions_list` instead; use `kind: "offer_code"` with the subscription's eligibility, mode, duration, periods and prices. Use `mode: "FREE_TRIAL"` for a free period, or a paid mode and discounted prices. Check the renewal terms.
3. Preview `offer_codes_generate` with `offer_code_id` from the campaign (or `app`, `product_id` and `campaign`). For each write, review the preview, then repeat with `confirm: true` and human approval.
   - Private gifts: `type: "one_time"`, `number_of_codes: 500`, `environment: "PRODUCTION"`, and `expiration_date` as YYYY-MM-DD, no more than six months ahead. Production IAP sizes: 500, 1000, 1500, 2000, 2500, 5000, 7500, 10000, 15000, 20000, 25000.
   - Testing: use `environment: "SANDBOX"` and a small batch (e.g. 10). [Apple](https://developer.apple.com/help/app-store-connect/manage-in-app-purchases/create-offer-codes-for-in-app-purchases/) allows sandbox codes before approval. Production requires the IAP Approved and the app Ready for Distribution.
   - One shared name: `type: "custom"`, `custom_code: "PROGIFT"`, `number_of_codes: 500`. Omit the expiration for no end date. Do not set an environment.
4. One-time values stay in the returned file `offer-codes/<batch_id>.csv` (0600, git-ignored). If `values_pending`, repeat with **only** `batch_id`. Never paste the CSV into chat. Give each recipient their code privately or send `https://apps.apple.com/redeem?ctx=offercodes&id=<appId>&code=<CODE>` using the numeric App Store app ID. Code expiry limits **redemption**, not ownership after redemption.

## Deliver the entitlement

- Present StoreKit's `.offerCodeRedemption` on iOS 16.3+ / macOS 15+. Listen to `Transaction.updates` from launch, verify transactions, deliver, then finish. Dismissing the sheet is not proof of purchase.
- Recompute from verified `Transaction.currentEntitlements` by product ID on launch and updates. A redeemed lifetime purchase is an ordinary non-consumable. It wins over subscription entitlements; a subscription expiry timer must never revoke it. Honor actual refunds and revocations.
- Lifetime does not cancel an existing subscription. Tell subscribers to cancel their auto-renewal in Apple's `manageSubscriptionsSheet` to stop further charges.
- Never grant access just because the environment is sandbox: App Review also uses sandbox. In TestFlight, redeem a sandbox code using a Sandbox Apple Account's offer-code settings. Check the unlock immediately, after relaunch and restore, and after an overlapping subscription expires.
