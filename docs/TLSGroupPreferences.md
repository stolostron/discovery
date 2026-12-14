# Webhook TLS Group Preferences

The discovery-operator webhook reads the cluster-scoped `APIServer/cluster`,
`FeatureGate/cluster`, and `ClusterVersion/version` resources during process
startup. It applies the selected profile's minimum TLS version and cipher
suites. Group preferences are applied only when `TLSGroupPreferences` is
reported enabled for `ClusterVersion.status.desired.version`. Go treats the
configured values as an allowed set and uses its own internal preference order;
the order supplied by the profile is not guaranteed.

## Profile behavior

- With the gate enabled, an explicitly selected Old, Intermediate, Modern, or
  custom profile supplies its groups. If no profile is selected,
  discovery uses the OpenShift Intermediate profile's compiled-in groups.
- A custom profile with no `groups` leaves `tls.Config.CurvePreferences` unset
  so Go selects its defaults.
- A disabled, unknown, or unreadable feature-gate state leaves group preferences
  unset. Gate status is resolved from the entry matching
  `ClusterVersion.status.desired.version`; absent or ambiguous state is treated
  as unknown.
- If the APIServer profile cannot be read, discovery retains its existing
  Intermediate TLS-version and cipher fallback and leaves group preferences
  unset. The underlying API read error is logged.
- Unknown or FIPS-incompatible configured groups are filtered. If an explicit
  list has no usable groups after filtering, discovery fails startup rather
  than silently enabling Go defaults.
- These resources are read at startup. Restart discovery-operator after
  changing the profile or feature gate for the webhook to use the new state.

| OpenShift `TLSGroup` | Go `tls.CurveID` | FIPS handling |
| --- | --- | --- |
| `X25519` | `tls.X25519` | Filtered |
| `secp256r1` | `tls.CurveP256` | Allowed |
| `secp384r1` | `tls.CurveP384` | Allowed |
| `secp521r1` | `tls.CurveP521` | Allowed |
| `X25519MLKEM768` | `tls.X25519MLKEM768` | Filtered |
| `SecP256r1MLKEM768` | `tls.SecP256r1MLKEM768` | Filtered |
| `SecP384r1MLKEM1024` | `tls.SecP384r1MLKEM1024` | Filtered |

The last two identifiers are recognized by their wire names because they are
newer than the typed group constants in this component's pinned
`openshift/api` dependency. They can still be returned by newer clusters and
are supported by the Go TLS runtime used by this component.

In FIPS mode, the filter follows the current P-curve-only allowlist in
[`openshift/library-go/pkg/crypto/tls_fips.go`](https://github.com/openshift/library-go/blob/master/pkg/crypto/tls_fips.go):
only NIST P-256, P-384, and P-521 remain. This intentionally excludes X25519
and all hybrid groups, including the two NIST-curve/ML-KEM hybrids, matching the
policy used by OpenShift components with the production OpenSSL FIPS backend.
The implementation uses Go's `crypto/fips140.Enabled()` to identify FIPS mode,
as does the OpenShift `library-go` helper. That code-level match does not replace
validation of this component's production builder and runtime.

## FIPS runtime validation

Build the image through the production RHTAP pipeline (`CGO_ENABLED=1` and
`GOEXPERIMENT=strictfipsruntime`) and deploy it on a non-production FIPS-enabled
cluster with `TLSGroupPreferences` enabled. Configure a custom profile with
`X25519` and `secp256r1`, then restart discovery-operator. Confirm its startup
log reports `fipsEnabled=true` and `groupCount=1`, that a P-256 handshake
succeeds, and that a client offering only X25519 is rejected. Next configure an
X25519-only profile and restart; startup should exit with the “none are
supported” error, and the error log should report `fipsEnabled=true` and
`configuredGroupCount=1`. On a non-FIPS cluster, the mixed profile should report
`fipsEnabled=false` and retain both groups. The `strictfipsruntime` production
build and these runtime checks remain unverified locally.

## API and feature-gate history

`TLSProfileSpec.Curves` and `TLSCurve` were introduced in
[openshift/api commit e11c769](https://github.com/openshift/api/commit/e11c7699a894d2dd6d746af1e8bf876d0ca408e9)
under the `TLSCurvePreferences` feature gate. They were renamed to
`TLSProfileSpec.Groups` and `TLSGroup` in
[commit 277d26d](https://github.com/openshift/api/commit/277d26dcb9b757752f49d6594053b58e1685e08b).
The `groups` API field is gated by `TLSGroupPreferences`, which is enabled in
DevPreview and TechPreview feature sets in the API revision used by this
component.

The component's minimum `github.com/openshift/api` dependency is
`v0.0.0-20260521142451-277d26dcb9b7`, which exposes `TLSProfileSpec.Groups` and
`TLSGroup`.

## Integration validation

Use a non-production OpenShift test cluster whose `FeatureGate/cluster` enables
`TLSGroupPreferences` (for example, a supported DevPreview or TechPreview
feature set). Confirm the `APIServer/cluster` schema exposes
`spec.tlsSecurityProfile.custom.groups`, configure a valid custom TLS profile
with a group list, and restart discovery-operator. Verify the enabled gate state
is selected for `ClusterVersion.status.desired.version`. Verify that a TLS
client offering a configured group can complete a handshake with the webhook
and that a client offering only a group outside the configured set cannot.
Also verify the disabled/unknown-gate, missing-profile, custom-omitted-groups,
APIServer-read-failure, and FIPS fallbacks.

The default 5.0.0-ec.4 cluster has `TLSGroupPreferences` disabled, so its API
schema does not expose `custom.groups` and it cannot be used to perform this
feature-gated integration validation. If no reachable non-production
gate-enabled cluster is available, record integration validation as blocked;
the parent issue's cluster validation requirement remains outstanding.
