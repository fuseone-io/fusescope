# 0013 · RUM session replay

- Status: proposed
- Deciders: FuseOne maintainers
- Issue: [#192](https://github.com/fuseone-io/fusescope/issues/192)
- Related: [ADR 0003](0003-real-user-monitoring.md) and [ADR 0010](0010-single-ingress.md)

## Context

A replay can show the interaction that preceded a browser error when
the trace and stack alone leave the sequence unclear. A recorder also
serializes DOM content that normal RUM avoids collecting. Its eligibility,
privacy controls and storage costs therefore need an independent decision.

## Decision

Keep replay off by default. If maintainers approve implementation in a
separate issue, start with a web-only pilot for opted-in organizations
and explicitly enabled applications and routes. Link a recording to an
existing RUM session so authorized investigators can open it from
Sessions or Errors. Limit capture to sanitized DOM snapshots, DOM changes,
click positions and scroll positions. Use a dedicated replay format and
an independent sample rate. Existing RUM collection can continue when
replay is disabled, sampled out or stopped.

Use `@rrweb/record` and `@rrweb/replay` as the recorder and player
candidates. Upstream uses the MIT license and supplies DOM blocking, text
and input masking, and configurable image, canvas and iframe capture.
A pilot must pin the exact package versions, audit transitive licenses
and obtain approval for the dependency under the RUM rules. A dedicated
dependency review can verify the package and browser bundle the pilot will
actually ship. [Upstream license](https://github.com/rrweb-io/rrweb/blob/main/LICENSE)
· [Package guidance](https://github.com/rrweb-io/rrweb/blob/main/packages/rrweb/README.md)
· [Recorder controls](https://github.com/rrweb-io/rrweb/blob/main/guide.md#options)

## Consent and capture policy

Require a separate positive replay consent decision from the application
before loading the recorder, taking a snapshot, buffering an event or
uploading a batch. Treat missing, expired or unknown consent as disabled.
On withdrawal, stop the recorder, drop unsent batches, cancel in-flight
uploads where possible and clear replay state before any new capture.
Previously stored recordings follow the retention and deletion controls
below. Resuming after a new positive decision starts a fresh recording.

Apply masking in the browser before capture data enters any queue or network
request. Mask all input values and DOM text by default. Block sensitive
subtrees and leave iframe contents, canvas, images, fonts, inline stylesheets,
console messages and network data outside the pilot. Retain only schema-
approved attributes and interaction fields. Remove URL query strings and
fragments, free-form attributes, and content from embedded or custom
elements unless explicitly supported by the sanitizer. Route allowlists
and block markers apply before the initial snapshot and after route changes.
A second allowlist validator at intake checks event shape and resource
bounds. Automated privacy fixtures must inspect the outbound bytes,
including dynamic DOM updates and consent transitions.

## Ingress, storage and access

Send bounded batches through a collector ingress dedicated to replay and
authenticating a write-only RUM application credential. Derive the organization
and application from the credential. Apply per-application and per-organization
quotas before durable writes. Control encoded and decoded size, event count,
and upload rate at intake. Key recordings by organization, application,
session and recording ID. Use the recording ID and batch sequence for
idempotency. Track expiry, byte totals and completeness in the metastore.
Persist private objects under the same tenant scope and keep deletion,
expiry and orphan cleanup consistent between objects and metadata.

Use an authenticated backend read path that checks the organization,
application and replay permission for every playback request. Audit reads
and deletions. Serve playback in an isolated player context with a
sandboxed document, disabled recorded scripts, no external network access
and no credential access from replay content. Test replay isolation with
synthetic hostile DOM and URL fixtures. Apply a kill switch per application
and per installation.

## Pilot limits and cost

Start with 1% of eligible sessions, up to ten minutes or 2 MiB compressed
per recording, and seven days of retention. Use a 256 KiB compressed batch
limit and a 1 MiB decoded batch limit. Stop capture on quota exhaustion
or when the client cannot deliver within its bounded buffer. Expiry and
deletion must cover all batches. Short-lived incomplete uploads need
orphan cleanup and count toward the storage quota until removed.

| Example workload | Projected steady state |
|---|---:|
| Eligible sessions per day | 1,000,000 |
| Sampled recordings at 1% | 10,000 per day |
| Assumed mean compressed recording size | 512 KiB |
| Compressed payload with seven-day retention | 34.2 GiB |
| Payload if every sampled recording reaches the 2 MiB cap | 136.7 GiB |
| Assumed mean of five batches per recording | 50,000 batch writes per day |

Multiply stored GiB, object writes and reads, and replay egress by the
deployment's applicable rates. Budget separately for the metastore,
replication, expiry operations and read requests. These are sizing
assumptions. Instrument a synthetic pilot to measure median and tail
recording size, batch count, player egress, client CPU and memory,
expiry lag and quota behavior. Establish deployment and client overhead
budgets from those measurements before expanding sampling or retention.

## Review and acceptance

Accepting this ADR decides the architecture and conditions for a future
pilot. Authorize implementation in a separate issue after agreeing on the
pilot audience, ownership and cost budget. A pilot's acceptance includes
privacy and consent tests, origin isolation, cross-organization access
checks, quota and deletion tests, and a browser-to-collector-to-player
sample linked to an existing RUM session.
