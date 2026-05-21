# iOS TODO

## Testing on a physical device (local only — do not commit)

To hit the local API stack from an iPhone on the same WiFi:

1. `AtBatWatch/APIClient.swift` line 7: change `http://localhost:8000` to `http://<mac-lan-ip>:8000`
2. `AtBatWatch/Info.plist`: replace the `NSExceptionDomains` block with `NSAllowsArbitraryLoads: true`

Revert both before committing.
