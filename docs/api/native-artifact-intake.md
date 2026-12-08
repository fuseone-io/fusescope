# Native artifact intake

The collector's native upload receiver uses the backend intake defined by
[ADR 0010](../adr/0010-single-ingress.md) and
[ADR 0011](../adr/0011-native-symbolication.md).

## Backend configuration

The intake shares the authenticated TLS OpAMP listener for ingress collectors.
Set `nativeartifacts.intake.signing_key_file` to a 32-byte random signing key
encoded as 64 hexadecimal characters. Backend replicas serving the same
collectors use the same file contents. Set `nativeartifacts.intake.cgroup_root`
to a delegated Linux cgroup v2 subtree with its memory controller enabled.
Set `nativeartifacts.intake.quota_bytes` to the native artifact quota per
organization. The listener requires the existing TLS OpAMP token and
certificate configuration.

On a policy push, the backend sends the authenticated ingress collector an
OpAMP custom message under `io.fuseone.fusescope.ingest.v1`. The type is
`artifactCredential` and its data is a JSON object with `token` and
`expiresAt`. The expiry is a UTC RFC 3339 timestamp. The token lasts 15 minutes
and is refreshed with the policy. The collector keeps it in memory.

## Wire contract

`POST /internal/v1/artifacts/native` is registered on that TLS listener when
intake is configured. Send one uncompressed ELF debug file or Mach-O DWARF
member as `application/octet-stream`, limited to 16 MiB.

| Header | Value |
| --- | --- |
| `Authorization` | Bearer credential issued to the collector |
| `FuseScope-Artifact-Key` | Original CI ingestion key with the `artifacts` signal |
| `FuseScope-Artifact-Organization` | Organization from the collector's authenticated key |
| `FuseScope-Artifact-Kind` | `debuginfo` or `dsym` |
| `FuseScope-Artifact-Identity` | Lowercase ELF build ID or Mach-O UUID in hexadecimal |
| `FuseScope-Artifact-Architecture` | Architecture declared by the uploader and verified from the file |
| `FuseScope-Artifact-Application` | Optional application UUID in the same organization |
| `FuseScope-Artifact-Release` and `FuseScope-Artifact-Service` | Optional provenance |

The backend rechecks the key's organization, signal and revocation status. On
success it returns HTTP 201 and a JSON object with `id` and `digest`. Retries
with the same binary and identity return the existing candidate. The response
uses 401 for a rejected collector credential, 403 for an unusable or
wrong-organization ingestion key, 409 for quota exhaustion, 413 for size and
422 for a rejected binary. Unavailable or busy intake returns 503.
