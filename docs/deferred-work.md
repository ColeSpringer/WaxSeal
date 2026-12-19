# Deferred work

WaxSeal work cut from an otherwise shipped change, or waiting on a sibling
repo, kept here so it's not forgotten.

Gate tags:

- `[in-repo]` nothing blocks it; it was cut for scope and is ours to
  build when picked up.
- `[upstream]` needs sibling-repo work first; the ask is in
  upstream-requests.md.

## Open entries

- `[upstream]` **Drop the visitor-data answer for stream tokens.** A served
  context's token is also cached under the context's visitor data, for a
  consumer that asks `/get_pot` for its stream token by that binding
  (upstream-requests.md, WaxTap). When WaxTap takes the token from the context,
  delete that second cache write in `playerContextServed` and the sentence
  about it in api.md.
