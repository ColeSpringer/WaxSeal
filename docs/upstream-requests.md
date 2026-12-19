# Upstream requests

What WaxSeal wants from the sibling Wax repos it depends on.

## WaxTap

- **The built-in sidecar asks for its stream token the old way.**
  `NewSidecarPOTokenProvider` binds a `gvs` request to visitor data, and a
  WEB-context stream fetches its token with that second call. Since December
  2026 YouTube honors a token from the daemon's own attestation only for a
  stream's first minute. The token that works is the one the daemon's browser
  streams the video with: `/player-context` returns it as `po_token`, and
  `/get_pot` returns it for the video ID under scope `gvs`. Wanted:
  `potoken.PlayerContext` carries the context's token and the WEB-context
  stream sends it, and `contentBinding` binds a `gvs` request to the video ID.

  *Workaround WaxSeal ships:* a `gvs` request bound to the visitor data of a
  served context is answered with the newest context's token, so a download
  that fetches its context and then its token streams in full. Two downloads
  interleaved through one daemon can be handed each other's token, which caps
  the stream and costs a retry. The session-only path has none: its `gvs`
  request names no video. `provider/` binds the video ID already.

- **The built-in sidecar's token refresh gets the rejected token back.** A
  SABR stream whose token YouTube rejects asks its provider again with
  `Request.Failure` set, and the sidecar sends the `/get_pot` request it sent
  before, which the daemon answers from its cache with the token that failed.
  Wanted: a request that carries a `Failure` sends `bypass_cache: true`, which
  the daemon answers with a new token. It needs the ask above as well: a
  request bound to visitor data names no video for the browser to play again.
  `provider/` does both already.
