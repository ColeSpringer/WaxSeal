# Upstream requests

What WaxSeal wants from the sibling Wax repos it depends on.

## WaxTap

- **`SidecarHealth` leaves out sessions YouTube refused.** A refused session
  is replaced, and past three in a row the next launch waits. Every tenant
  `/ping` answer counts the run in `consecutive_attestation_refusals`, beside
  `consecutive_launch_failures`, and keeps it above 0 until a session passes
  its streaming proof, after the wait and beside a session launched since.
  `PingSidecar` does not read it, so a consumer sees the refusal only in
  `Error`, or in `RetryAfter` while the wait is open. Real use: WaxDeck's
  sidecar tile reads a refused daemon as ready once the wait has passed.
  Wanted: `SidecarHealth` carries the count, as `LaunchFailures` carries the
  other.

  *Workaround WaxSeal ships:* none; a consumer that reads `/ping` itself has
  the field.
