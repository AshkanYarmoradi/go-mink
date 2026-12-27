# Re-encrypt a stream in place

Run `go run ./examples/reencrypt-inplace` at the repository root.
This example uses one memory adapter and a temporary local provider.
It does not connect to a real database.

1. Write a registration event without field encryption.
2. Open a store over the same adapter with protection configured for `email`.
3. Call `ReEncryptStreamInPlace` and compare the raw record with the decoded event.
4. Revoke the demonstration key and inspect the resulting read behavior.

The rewrite retains the stream ID, version and position. Ordinary appends
leave old records alone. Before attempting a persistent backfill, coordinate
writers and consumers, plan recovery and verify which events reference each
key. See the [feed ordering limitation](../../website/docs/advanced/architecture-review.md)
and [governance guide](../../website/docs/security.md).
