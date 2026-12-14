# Pub/Sub integration tests

The standalone and cluster examples use the same configuration as the other
Entra ID examples. Run `./run_example_tests.sh` from the parent directory with
`GO_REDIS_REF` set to the go-redis commit under test.

## Recovery with a local authentication fixture

`TestPubSubEntraReconnect` disconnects only its own subscriber. It checks both
a still-valid cached token during renewal and a new token issued while the
replacement is asking for credentials. `TestPubSubEntraMultiDB` makes the
first member fail a health check and verifies that two handles keep sharing
one subscription after automatic failover and five renewals.

`TestPubSubEntraSSubscribeRotation` uses one cluster endpoint backed by three
shards. After the initial six channel confirmations and each of five renewals,
it allows up to three seconds for one named subscriber with the current token
and exactly one registration per channel. RESP2 must replace the socket and
RESP3 must keep it. Each `SPUBLISH` must report one recipient and the original
handle must receive the matching channel and generation.

These cases require an isolated fixture. Without `ENTRA_PUBSUB_FIXTURE` they
skip. The fixture runner should execute each case and protocol in a fresh
process and check its individual PASS result. For example, from this module
with the desired go-redis revision selected, run

```sh
ENTRA_PUBSUB_FIXTURE=/path/to/temporary-fixture.json \
  go test -race -count=1 -v -timeout=35s \
  -run '^TestPubSubEntraReconnect$/^RESP2$' .
```

The JSON file describes one test run. Use only short-lived synthetic credentials
and remove the file after the run.

* `oid` is the subscriber's object ID.
* `members` contains one entry for reconnect or sharded rotation, or two entries for
  MultiDB, each with a loopback `addr` (IP and port), `user` and `password` for a
  separate identity allowed to run `CLIENT LIST` and `PUBLISH`. The proxy must
  expose the peer address of the named subscriber. For sharded rotation the
  endpoint must support cluster discovery and the separate identity needs
  `PUBSUB SHARDNUMSUB` and `SPUBLISH` for all six channels.
* `tokens` contains six distinct managed identity responses for that object
  ID, in order. Each has `access_token` (JWT with an `oid` claim), `expires_on`
  (Unix seconds, about two minutes ahead), `token_type` (`Bearer`) and
  `resource` (`https://redis.azure.com`). Register them with each member's
  mock authentication service before starting the test.

The Go test serves the responses to MSAL over loopback and controls when
each renewal completes. The fixture runner should also check the mock's
per-token validation counters on the active member. Never use production
credentials or external endpoints for these tests.
