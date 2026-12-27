# Local copy of go-ble

Copied from https://github.com/wimaha/ble_BleConnectFix at commit `b933489a83fc`,
used through the `replace` directive in the main `go.mod`.

Changes on top of it:

- `linux/hci/gap.go`, `linux/hci/hci.go`: `Dial` no longer hangs forever when the
  connection completes while it is being canceled. A connection no `Dial` waits for
  is closed. Test: `linux/hci/dial_race_test.go`.
