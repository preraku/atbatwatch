# APNs push notification setup

The delivery worker sends APNs pushes to iOS users who registered a device
token via `PATCH /me/device-token`. APNs uses token-based auth with a `.p8`
signing key — no certificates, the key never expires.

## One-time Apple setup

1. In [Apple Developer → Certificates, Identifiers & Profiles → Keys](https://developer.apple.com/account/resources/authkeys/list),
   create a new key with **Apple Push Notifications service (APNs)** enabled.
2. Download the `.p8` file (**one chance only** — store it somewhere safe) and
   note the **Key ID** shown next to it.
3. Note your **Team ID** (top right of the developer account page).

## Delivery worker configuration

All config comes from env vars (in production, `.env`):

| Variable | Value |
|---|---|
| `APNS_KEY_PATH` **or** `APNS_KEY_BASE64` | Path to the `.p8` file, or its contents base64-encoded (`base64 -i AuthKey_XXXX.p8`). The base64 form avoids a volume mount in Docker. |
| `APNS_KEY_ID` | Key ID from step 2 |
| `APNS_TEAM_ID` | Team ID from step 3 |
| `APNS_TOPIC` | App bundle ID: `com.prerak.upadhyaya.AtBatWatch` |
| `APNS_BASE_URL` | Omit for the **sandbox** (default, matches Xcode development builds). Set `https://api.push.apple.com` for TestFlight/App Store builds. |

If none of the key vars are set, APNs delivery is disabled and the worker is
Discord-only (logged at startup).

Sandbox vs production matters: a token issued to a development build only
works against the sandbox host and vice versa (`BadDeviceToken` otherwise).

## Behavior

- A user with both a Discord webhook and a device token gets both; one
  `notification_log` row per event either way.
- On `410 Unregistered` / `BadDeviceToken` (app uninstalled, token rotated)
  the worker clears `users.device_token` and does not retry.
- Metrics: `apns_notifications_delivered_total`, plus `delivery_errors_total`
  with types `apns` and `apns_unregistered`.

## Local testing

The acceptance stack points `APNS_BASE_URL` at the webhook-capture stub with a
test-only key (`fixtures/apns_test_key.p8`) — see
`acceptance/contracts/test_apns_delivery.py`. Real pushes can't be tested in
the simulator; use a physical device with the API reachable over LAN
(`ios/TODO.md`) and the sandbox APNs environment.
