// Copyright Contributors to the Open Cluster Management project

package ocm

import (
	"context"
	"crypto/tls"
	"fmt"
	"os"

	configv1 "github.com/openshift/api/config/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// UnitTestEnvVar is the environment variable for unit testing.
	UnitTestEnvVar = "UNIT_TEST"

	tlsGroupPreferencesFeatureGate configv1.FeatureGateName = "TLSGroupPreferences"
	// These groups are newer than the TLSGroup constants in the pinned
	// openshift/api revision, but their values are valid on current clusters.
	tlsGroupSecP256r1MLKEM768  configv1.TLSGroup = "SecP256r1MLKEM768"
	tlsGroupSecP384r1MLKEM1024 configv1.TLSGroup = "SecP384r1MLKEM1024"
)

var tlsLog = log.Log.WithName("ocm-tls")

// DefaultAPIServerTLSProfile returns a copy of the OpenShift Intermediate
// profile, including its compiled-in group defaults.
func DefaultAPIServerTLSProfile() *configv1.TLSProfileSpec {
	profile := *configv1.TLSProfiles[configv1.TLSProfileIntermediateType]
	profile.Ciphers = append([]string(nil), profile.Ciphers...)
	profile.Groups = append([]configv1.TLSGroup(nil), profile.Groups...)

	return &profile
}

// GetAPIServerTLSProfile retrieves the TLS security profile from the OpenShift APIServer resource.
// The bool reports whether a profile was explicitly selected. If no profile is
// set, the returned profile contains the Intermediate defaults and the caller
// can decide whether its groups are enabled by the cluster feature gate.
func GetAPIServerTLSProfile(ctx context.Context, cl client.Client) (*configv1.TLSProfileSpec, bool, error) {
	// If running in unit test mode, return default Intermediate profile
	if val, ok := os.LookupEnv(UnitTestEnvVar); ok && val == "true" {
		return DefaultAPIServerTLSProfile(), false, nil
	}

	apiServer := &configv1.APIServer{}
	err := cl.Get(ctx, types.NamespacedName{Name: "cluster"}, apiServer)
	if err != nil {
		tlsLog.V(1).Info("Failed to retrieve TLS configuration", "error", err.Error())
		return nil, false, fmt.Errorf("failed to retrieve TLS configuration: %w", err)
	}

	// If no TLS profile is set, use the default (Intermediate). The caller uses
	// the explicit-selection flag to apply its groups only when enabled.
	if apiServer.Spec.TLSSecurityProfile == nil {
		return DefaultAPIServerTLSProfile(), false, nil
	}

	profile := apiServer.Spec.TLSSecurityProfile

	// For predefined profiles (Old, Intermediate, Modern), use the map
	if profileSpec, ok := configv1.TLSProfiles[profile.Type]; ok {
		return profileSpec, true, nil
	}

	// For custom profile, return the inline spec
	if profile.Type == configv1.TLSProfileCustomType && profile.Custom != nil {
		return &profile.Custom.TLSProfileSpec, true, nil
	}

	// Fallback to Intermediate if something unexpected
	return DefaultAPIServerTLSProfile(), false, nil
}

// GetTLSGroupPreferencesEnabled returns the feature-gate state for the
// ClusterVersion the API server is currently reconciling. Missing or ambiguous
// status is returned as an error so callers can safely preserve Go defaults.
func GetTLSGroupPreferencesEnabled(ctx context.Context, cl client.Client) (bool, error) {
	clusterVersion := &configv1.ClusterVersion{}
	if err := cl.Get(ctx, types.NamespacedName{Name: "version"}, clusterVersion); err != nil {
		return false, fmt.Errorf("failed to retrieve ClusterVersion/version: %w", err)
	}
	version := clusterVersion.Status.Desired.Version
	if version == "" {
		return false, fmt.Errorf("ClusterVersion/version has no desired version")
	}

	featureGate := &configv1.FeatureGate{}
	if err := cl.Get(ctx, types.NamespacedName{Name: "cluster"}, featureGate); err != nil {
		return false, fmt.Errorf("failed to retrieve FeatureGate/cluster: %w", err)
	}

	for _, versionGates := range featureGate.Status.FeatureGates {
		if versionGates.Version != version {
			continue
		}
		isEnabled := false
		isDisabled := false
		for _, enabled := range versionGates.Enabled {
			if enabled.Name == tlsGroupPreferencesFeatureGate {
				isEnabled = true
			}
		}
		for _, disabled := range versionGates.Disabled {
			if disabled.Name == tlsGroupPreferencesFeatureGate {
				isDisabled = true
			}
		}
		if isEnabled == isDisabled {
			return false, fmt.Errorf("TLSGroupPreferences state is missing or ambiguous for ClusterVersion %q", version)
		}
		return isEnabled, nil
	}

	return false, fmt.Errorf("FeatureGate/cluster has no status for ClusterVersion %q", version)
}

// TLSGroupsForWebhook selects profile groups only when the feature gate and
// profile read are both known to be available. When no profile was selected,
// the feature uses the OpenShift Intermediate profile's compiled-in groups.
func TLSGroupsForWebhook(profile *configv1.TLSProfileSpec, profileSelected, profileAvailable, featureGateEnabled bool) []configv1.TLSGroup {
	if !profileAvailable || !featureGateEnabled {
		return nil
	}
	if !profileSelected {
		return configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Groups
	}
	if profile == nil {
		return nil
	}

	return profile.Groups
}

// ConvertTLSGroups converts OpenShift TLS group names to crypto/tls curve IDs.
// Groups that are unknown to this binary or incompatible with FIPS mode are
// skipped. A nil slice means groups were omitted; a non-nil list that contains
// no usable group is an error so callers do not accidentally restore Go's
// unrestricted defaults.
func ConvertTLSGroups(groups []configv1.TLSGroup, fipsEnabled bool) ([]tls.CurveID, error) {
	if groups == nil {
		return nil, nil
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("TLS profile explicitly configures an empty groups list")
	}

	var result []tls.CurveID
	seen := make(map[tls.CurveID]struct{}, len(groups))
	for _, group := range groups {
		curve, ok := tlsGroupToCurve(group)
		if !ok {
			tlsLog.Info("Ignoring unsupported TLS group", "group", group)
			continue
		}

		if fipsEnabled && !isFIPSApprovedTLSGroup(group) {
			tlsLog.Info("Ignoring TLS group that is not approved in FIPS mode", "group", group)
			continue
		}

		if _, duplicate := seen[curve]; duplicate {
			continue
		}
		seen[curve] = struct{}{}
		result = append(result, curve)
	}

	if len(result) == 0 {
		return nil, fmt.Errorf("TLS profile explicitly configures groups, but none are supported in this runtime")
	}

	return result, nil
}

func tlsGroupToCurve(group configv1.TLSGroup) (tls.CurveID, bool) {
	switch group {
	case configv1.TLSGroupX25519:
		return tls.X25519, true
	case configv1.TLSGroupSecP256r1:
		return tls.CurveP256, true
	case configv1.TLSGroupSecP384r1:
		return tls.CurveP384, true
	case configv1.TLSGroupSecP521r1:
		return tls.CurveP521, true
	case configv1.TLSGroupX25519MLKEM768:
		return tls.X25519MLKEM768, true
	case tlsGroupSecP256r1MLKEM768:
		return tls.SecP256r1MLKEM768, true
	case tlsGroupSecP384r1MLKEM1024:
		return tls.SecP384r1MLKEM1024, true
	default:
		return 0, false
	}
}

func isFIPSApprovedTLSGroup(group configv1.TLSGroup) bool {
	switch group {
	case configv1.TLSGroupSecP256r1, configv1.TLSGroupSecP384r1, configv1.TLSGroupSecP521r1:
		return true
	default:
		return false
	}
}

// ConvertTLSVersion converts OpenShift TLSProtocolVersion string to crypto/tls uint16 constant.
// Returns tls.VersionTLS12 as default if the version string is not recognized.
func ConvertTLSVersion(version configv1.TLSProtocolVersion) uint16 {
	switch version {
	case configv1.VersionTLS10:
		return tls.VersionTLS10
	case configv1.VersionTLS11:
		return tls.VersionTLS11
	case configv1.VersionTLS12:
		return tls.VersionTLS12
	case configv1.VersionTLS13:
		return tls.VersionTLS13
	default:
		// Default to TLS 1.2 for safety
		return tls.VersionTLS12
	}
}

// ConvertCipherSuites converts OpenShift cipher suite names (OpenSSL format) to crypto/tls uint16 constants.
// TLS 1.3 cipher suites are managed automatically by Go and cannot be configured, so they are filtered out.
// Only returns cipher suites applicable to TLS ≤ 1.2.
func ConvertCipherSuites(cipherNames []string) []uint16 {
	// Mapping from OpenSSL cipher names to crypto/tls constants
	// Only includes cipher suites that exist in Go's crypto/tls package
	cipherMap := map[string]uint16{
		// TLS 1.2 ECDHE ciphers (GCM and ChaCha20)
		"ECDHE-RSA-AES128-GCM-SHA256":   tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		"ECDHE-RSA-AES256-GCM-SHA384":   tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		"ECDHE-ECDSA-AES128-GCM-SHA256": tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		"ECDHE-ECDSA-AES256-GCM-SHA384": tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		"ECDHE-RSA-CHACHA20-POLY1305":   tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		"ECDHE-ECDSA-CHACHA20-POLY1305": tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,

		// TLS 1.2 ECDHE ciphers (CBC)
		"ECDHE-RSA-AES128-SHA256":   tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
		"ECDHE-RSA-AES128-SHA":      tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		"ECDHE-ECDSA-AES128-SHA256": tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256,
		"ECDHE-ECDSA-AES128-SHA":    tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
		"ECDHE-RSA-AES256-SHA":      tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		"ECDHE-ECDSA-AES256-SHA":    tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,

		// RSA ciphers
		"AES128-GCM-SHA256": tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
		"AES256-GCM-SHA384": tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
		"AES128-SHA256":     tls.TLS_RSA_WITH_AES_128_CBC_SHA256,
		"AES128-SHA":        tls.TLS_RSA_WITH_AES_128_CBC_SHA,
		"AES256-SHA":        tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		"DES-CBC3-SHA":      tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA,
	}

	var result []uint16
	for _, name := range cipherNames {
		// Skip TLS 1.3 cipher suites (they start with TLS_ prefix and are auto-managed)
		if len(name) > 4 && name[:4] == "TLS_" {
			continue
		}

		if cipher, ok := cipherMap[name]; ok {
			result = append(result, cipher)
		}
		// Silently skip unsupported cipher suites - Go may not support all OpenSSL ciphers
	}

	return result
}
