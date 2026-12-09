// Copyright Contributors to the Open Cluster Management project

package ocm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"reflect"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestConvertTLSGroups(t *testing.T) {
	tests := []struct {
		name    string
		groups  []configv1.TLSGroup
		fips    bool
		want    []tls.CurveID
		wantErr bool
		wantNil bool
	}{
		{
			name:    "omitted groups preserve Go defaults",
			groups:  nil,
			wantNil: true,
		},
		{
			name:    "empty configured list is rejected",
			groups:  []configv1.TLSGroup{},
			wantErr: true,
		},
		{
			name: "all supported groups",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupX25519,
				configv1.TLSGroupSecP256r1,
				configv1.TLSGroupSecP384r1,
				configv1.TLSGroupSecP521r1,
				configv1.TLSGroupX25519MLKEM768,
				tlsGroupSecP256r1MLKEM768,
				tlsGroupSecP384r1MLKEM1024,
			},
			want: []tls.CurveID{
				tls.X25519,
				tls.CurveP256,
				tls.CurveP384,
				tls.CurveP521,
				tls.X25519MLKEM768,
				tls.SecP256r1MLKEM768,
				tls.SecP384r1MLKEM1024,
			},
		},
		{
			name: "unsupported group is filtered when a supported group remains",
			groups: []configv1.TLSGroup{
				configv1.TLSGroup("unsupported-group"),
				configv1.TLSGroupSecP256r1,
			},
			want: []tls.CurveID{tls.CurveP256},
		},
		{
			name:    "unsupported-only list is rejected",
			groups:  []configv1.TLSGroup{configv1.TLSGroup("unsupported-group")},
			wantErr: true,
		},
		{
			name: "FIPS mode filters non-approved groups",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupX25519,
				configv1.TLSGroupX25519MLKEM768,
				configv1.TLSGroupSecP256r1,
				configv1.TLSGroupSecP384r1,
				configv1.TLSGroupSecP521r1,
				tlsGroupSecP256r1MLKEM768,
				tlsGroupSecP384r1MLKEM1024,
			},
			fips: true,
			want: []tls.CurveID{tls.CurveP256, tls.CurveP384, tls.CurveP521},
		},
		{
			name: "FIPS mode rejects a list with no approved groups",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupX25519,
				configv1.TLSGroupX25519MLKEM768,
			},
			fips:    true,
			wantErr: true,
		},
		{
			name: "duplicate groups are removed",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupSecP256r1,
				configv1.TLSGroupSecP256r1,
			},
			want: []tls.CurveID{tls.CurveP256},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ConvertTLSGroups(tt.groups, tt.fips)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ConvertTLSGroups() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("ConvertTLSGroups() = %v, want nil", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ConvertTLSGroups() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDefaultAPIServerTLSProfile(t *testing.T) {
	got := DefaultAPIServerTLSProfile()
	want := configv1.TLSProfiles[configv1.TLSProfileIntermediateType]

	if got.MinTLSVersion != want.MinTLSVersion {
		t.Errorf("MinTLSVersion = %q, want %q", got.MinTLSVersion, want.MinTLSVersion)
	}
	if !reflect.DeepEqual(got.Ciphers, want.Ciphers) {
		t.Errorf("Ciphers = %v, want %v", got.Ciphers, want.Ciphers)
	}
	if !reflect.DeepEqual(got.Groups, want.Groups) {
		t.Errorf("Groups = %v, want Intermediate defaults %v", got.Groups, want.Groups)
	}
	if len(got.Groups) > 0 && len(want.Groups) > 0 && &got.Groups[0] == &want.Groups[0] {
		t.Error("Groups slice aliases the shared OpenShift profile")
	}
}

func TestGetAPIServerTLSProfile(t *testing.T) {
	t.Setenv(UnitTestEnvVar, "false")

	customGroups := []configv1.TLSGroup{configv1.TLSGroupSecP256r1}
	tests := []struct {
		name          string
		profile       *configv1.TLSSecurityProfile
		wantGroups    []configv1.TLSGroup
		wantSelected  bool
		wantReadError bool
	}{
		{
			name:       "omitted profile returns Intermediate settings but is not selected",
			wantGroups: configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Groups,
		},
		{
			name: "custom profile groups are returned",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{Groups: customGroups},
				},
			},
			wantGroups:   customGroups,
			wantSelected: true,
		},
		{
			name: "predefined Modern profile groups are returned",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileModernType,
			},
			wantGroups:   configv1.TLSProfiles[configv1.TLSProfileModernType].Groups,
			wantSelected: true,
		},
		{
			name: "predefined Old profile groups are returned",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileOldType,
			},
			wantGroups:   configv1.TLSProfiles[configv1.TLSProfileOldType].Groups,
			wantSelected: true,
		},
		{
			name: "predefined Intermediate profile groups are returned",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			},
			wantGroups:   configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Groups,
			wantSelected: true,
		},
		{
			name: "custom profile with omitted groups preserves Go defaults",
			profile: &configv1.TLSSecurityProfile{
				Type:   configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{},
			},
			wantSelected: true,
		},
		{
			name: "unexpected profile falls back to Intermediate and is not selected",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileType("unexpected"),
			},
			wantGroups: configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Groups,
		},
		{
			name:          "APIServer read failure is returned to caller",
			wantReadError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := configv1.AddToScheme(scheme); err != nil {
				t.Fatalf("add config API to scheme: %v", err)
			}

			var objects []client.Object
			if !tt.wantReadError {
				objects = append(objects, &configv1.APIServer{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
					Spec:       configv1.APIServerSpec{TLSSecurityProfile: tt.profile},
				})
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

			got, selected, err := GetAPIServerTLSProfile(context.Background(), cl)
			if tt.wantReadError {
				if err == nil {
					t.Fatal("GetAPIServerTLSProfile() error = nil, want read error")
				}
				if selected {
					t.Fatal("profileSelected = true on read error, want false")
				}
				return
			}
			if err != nil {
				t.Fatalf("GetAPIServerTLSProfile() error = %v", err)
			}
			if selected != tt.wantSelected {
				t.Errorf("profileSelected = %v, want %v", selected, tt.wantSelected)
			}
			if !reflect.DeepEqual(got.Groups, tt.wantGroups) {
				t.Errorf("Groups = %v, want %v", got.Groups, tt.wantGroups)
			}
			if tt.profile == nil && got.MinTLSVersion != configv1.VersionTLS12 {
				t.Errorf("default MinTLSVersion = %q, want %q", got.MinTLSVersion, configv1.VersionTLS12)
			}
		})
	}
}

func TestGetAPIServerTLSProfileUnitTestModePreservesGoGroupDefaults(t *testing.T) {
	t.Setenv(UnitTestEnvVar, "true")

	got, selected, err := GetAPIServerTLSProfile(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetAPIServerTLSProfile() error = %v", err)
	}
	if selected {
		t.Error("profileSelected = true in unit-test fallback, want false")
	}
	if !reflect.DeepEqual(got.Groups, configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Groups) {
		t.Errorf("Groups = %v, want Intermediate defaults", got.Groups)
	}
}

func TestGetTLSGroupPreferencesEnabled(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		featureGate *configv1.FeatureGate
		wantEnabled bool
		wantErr     bool
	}{
		{
			name:    "feature enabled for desired cluster version",
			version: "4.20.1",
			featureGate: featureGateWithVersions(
				featureGateDetails("4.19.0", nil, []configv1.FeatureGateName{tlsGroupPreferencesFeatureGate}),
				featureGateDetails("4.20.1", []configv1.FeatureGateName{tlsGroupPreferencesFeatureGate}, nil),
			),
			wantEnabled: true,
		},
		{
			name:    "feature disabled for desired cluster version",
			version: "4.20.1",
			featureGate: featureGateWithVersions(
				featureGateDetails("4.20.1", nil, []configv1.FeatureGateName{tlsGroupPreferencesFeatureGate}),
			),
		},
		{
			name:        "status has no desired version entry",
			version:     "4.20.1",
			featureGate: featureGateWithVersions(featureGateDetails("4.19.0", nil, nil)),
			wantErr:     true,
		},
		{
			name:        "desired version does not report the gate",
			version:     "4.20.1",
			featureGate: featureGateWithVersions(featureGateDetails("4.20.1", nil, nil)),
			wantErr:     true,
		},
		{
			name:    "conflicting status is unknown",
			version: "4.20.1",
			featureGate: featureGateWithVersions(featureGateDetails(
				"4.20.1",
				[]configv1.FeatureGateName{tlsGroupPreferencesFeatureGate},
				[]configv1.FeatureGateName{tlsGroupPreferencesFeatureGate},
			)),
			wantErr: true,
		},
		{
			name:    "missing FeatureGate is unknown",
			version: "4.20.1",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterVersion := &configv1.ClusterVersion{
				ObjectMeta: metav1.ObjectMeta{Name: "version"},
				Status:     configv1.ClusterVersionStatus{Desired: configv1.Release{Version: tt.version}},
			}
			objects := []client.Object{clusterVersion}
			if tt.featureGate != nil {
				objects = append(objects, tt.featureGate)
			}
			cl := newConfigFakeClient(t, objects...)

			got, err := GetTLSGroupPreferencesEnabled(context.Background(), cl)
			if (err != nil) != tt.wantErr {
				t.Fatalf("GetTLSGroupPreferencesEnabled() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.wantEnabled {
				t.Errorf("GetTLSGroupPreferencesEnabled() = %v, want %v", got, tt.wantEnabled)
			}
		})
	}
}

func TestTLSGroupsForWebhook(t *testing.T) {
	customGroups := []configv1.TLSGroup{configv1.TLSGroupSecP256r1}
	customProfile := &configv1.TLSProfileSpec{Groups: customGroups}
	intermediateGroups := configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Groups

	tests := []struct {
		name             string
		profile          *configv1.TLSProfileSpec
		profileSelected  bool
		profileAvailable bool
		gateEnabled      bool
		want             []configv1.TLSGroup
	}{
		{
			name:             "enabled gate and named profile use profile groups",
			profile:          customProfile,
			profileSelected:  true,
			profileAvailable: true,
			gateEnabled:      true,
			want:             customGroups,
		},
		{
			name:             "enabled gate without selected profile uses Intermediate groups",
			profile:          DefaultAPIServerTLSProfile(),
			profileAvailable: true,
			gateEnabled:      true,
			want:             intermediateGroups,
		},
		{
			name:             "custom profile with omitted groups keeps Go defaults",
			profile:          &configv1.TLSProfileSpec{},
			profileSelected:  true,
			profileAvailable: true,
			gateEnabled:      true,
		},
		{
			name:             "disabled gate keeps Go defaults",
			profile:          customProfile,
			profileSelected:  true,
			profileAvailable: true,
		},
		{
			name:             "disabled gate keeps Go defaults when no profile is selected",
			profile:          DefaultAPIServerTLSProfile(),
			profileAvailable: true,
		},
		{
			name:            "profile read failure keeps Go defaults",
			profile:         DefaultAPIServerTLSProfile(),
			gateEnabled:     true,
			profileSelected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TLSGroupsForWebhook(tt.profile, tt.profileSelected, tt.profileAvailable, tt.gateEnabled)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("TLSGroupsForWebhook() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTLSGroupsForWebhookUnknownGate(t *testing.T) {
	clusterVersion := &configv1.ClusterVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "version"},
		Status:     configv1.ClusterVersionStatus{Desired: configv1.Release{Version: "4.20.1"}},
	}
	featureGate := featureGateWithVersions(featureGateDetails(
		"4.19.0",
		[]configv1.FeatureGateName{tlsGroupPreferencesFeatureGate},
		nil,
	))
	cl := newConfigFakeClient(t, clusterVersion, featureGate)

	gateEnabled, err := GetTLSGroupPreferencesEnabled(context.Background(), cl)
	if err == nil {
		t.Fatal("GetTLSGroupPreferencesEnabled() error = nil, want unknown gate state error")
	}
	if gateEnabled {
		t.Fatal("GetTLSGroupPreferencesEnabled() = true on error, want false")
	}

	profile := &configv1.TLSProfileSpec{Groups: []configv1.TLSGroup{configv1.TLSGroupSecP256r1}}
	got := TLSGroupsForWebhook(profile, true, true, gateEnabled)
	if got != nil {
		t.Errorf("TLSGroupsForWebhook() = %v, want nil for unknown gate state", got)
	}
}

func TestTLSGroupPreferencesHandshake(t *testing.T) {
	allowed, err := ConvertTLSGroups([]configv1.TLSGroup{configv1.TLSGroupSecP256r1}, false)
	if err != nil {
		t.Fatalf("ConvertTLSGroups(allowed) error = %v", err)
	}
	rejected, err := ConvertTLSGroups([]configv1.TLSGroup{configv1.TLSGroupSecP384r1}, false)
	if err != nil {
		t.Fatalf("ConvertTLSGroups(rejected) error = %v", err)
	}

	t.Run("configured group negotiates", func(t *testing.T) {
		if err := tlsHandshakeWithPreferences(t, allowed, allowed); err != nil {
			t.Fatalf("handshake with configured group failed: %v", err)
		}
	})
	t.Run("group outside configured set is rejected", func(t *testing.T) {
		if err := tlsHandshakeWithPreferences(t, allowed, rejected); err == nil {
			t.Fatal("handshake succeeded without a shared configured group")
		}
	})
}

func tlsHandshakeWithPreferences(t *testing.T, serverGroups, clientGroups []tls.CurveID) error {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate test certificate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{"localhost"},
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create test certificate: %v", err)
	}
	certificate, err := x509.ParseCertificate(certificateDER)
	if err != nil {
		t.Fatalf("parse test certificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := clientConn.SetDeadline(deadline); err != nil {
		t.Fatalf("set client deadline: %v", err)
	}
	if err := serverConn.SetDeadline(deadline); err != nil {
		t.Fatalf("set server deadline: %v", err)
	}

	server := tls.Server(serverConn, &tls.Config{
		Certificates:     []tls.Certificate{{Certificate: [][]byte{certificateDER}, PrivateKey: key, Leaf: certificate}},
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: serverGroups,
	})
	client := tls.Client(clientConn, &tls.Config{
		ServerName:       "localhost",
		RootCAs:          roots,
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: clientGroups,
	})
	serverResult := make(chan error, 1)
	go func() { serverResult <- server.Handshake() }()
	clientErr := client.Handshake()
	serverErr := <-serverResult
	if clientErr != nil {
		return clientErr
	}
	return serverErr
}

func newConfigFakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := configv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add config API to scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func featureGateWithVersions(versions ...configv1.FeatureGateDetails) *configv1.FeatureGate {
	return &configv1.FeatureGate{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.FeatureGateStatus{FeatureGates: versions},
	}
}

func featureGateDetails(version string, enabled, disabled []configv1.FeatureGateName) configv1.FeatureGateDetails {
	details := configv1.FeatureGateDetails{Version: version}
	for _, name := range enabled {
		details.Enabled = append(details.Enabled, configv1.FeatureGateAttributes{Name: name})
	}
	for _, name := range disabled {
		details.Disabled = append(details.Disabled, configv1.FeatureGateAttributes{Name: name})
	}
	return details
}
