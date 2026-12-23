package configresolver

import (
	"context"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	coreapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/testhelper"
)

func TestIsPrivateNamespace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ns   string
		want bool
	}{
		{ns: "ocp", want: false},
		{ns: "ocp-priv", want: true},
		{ns: "ocp-arm64-priv", want: true},
		{ns: "ocp-private", want: true},
		{ns: "myprivtest", want: false},
		{ns: "privilege", want: false},
	} {
		t.Run(tc.ns, func(t *testing.T) {
			if got := isPrivateNamespace(tc.ns); got != tc.want {
				t.Fatalf("isPrivateNamespace(%q)=%v, want %v", tc.ns, got, tc.want)
			}
		})
	}
}

func TestPublicFollowAllowed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ns   string
		want bool
	}{
		{ns: "ocp", want: true},
		{ns: "ocp-arm64", want: true},
		{ns: "origin", want: true},
		{ns: "ocp-priv", want: false},
		{ns: "ocp-priv-x", want: false},
		{ns: "ci", want: false},
	} {
		t.Run(tc.ns, func(t *testing.T) {
			if got := publicFollowAllowed(tc.ns); got != tc.want {
				t.Fatalf("publicFollowAllowed(%q)=%v, want %v", tc.ns, got, tc.want)
			}
		})
	}
}

func TestParseFollowValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		raw     string
		wantNS  string
		wantIS  string
		wantErr string
	}{
		{name: "empty"},
		{name: "imagestream", raw: "ocp:5.0", wantNS: "ocp", wantIS: "5.0"},
		{name: "extended name", raw: "ocp-priv:5.0.art12387", wantNS: "ocp-priv", wantIS: "5.0.art12387"},
		{name: "payload rejected for now", raw: "quay.io/openshift-release-dev/ocp-release:4.22.24-x86_64", wantErr: "payload follow targets are not supported yet"},
		{name: "invalid", raw: "not-valid", wantErr: "invalid imagestream follow value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseFollowValue(tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if tc.wantNS == "" {
				if got != nil {
					t.Fatalf("got %#v, want nil", got)
				}
				return
			}
			if got.namespace != tc.wantNS || got.name != tc.wantIS {
				t.Fatalf("got %s/%s, want %s/%s", got.namespace, got.name, tc.wantNS, tc.wantIS)
			}
		})
	}
}

func TestLocalIntegratedStreamFollowChain(t *testing.T) {
	if err := imagev1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}

	priv := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "5.0",
			Namespace: "ocp-priv",
			Annotations: map[string]string{
				api.ImageStreamBaseAnnotation: "ocp:5.0",
			},
		},
		Spec: imagev1.ImageStreamSpec{
			Tags: []imagev1.TagReference{{
				Name: "overlay-only",
				From: &coreapi.ObjectReference{Kind: "DockerImage", Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:overlay"},
			}},
		},
	}
	public := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "5.0",
			Namespace: "ocp",
			Annotations: map[string]string{
				"release.openshift.io/config": `{"name":"5.0.0-0.nightly"}`,
			},
		},
		Spec: imagev1.ImageStreamSpec{
			Tags: []imagev1.TagReference{
				{Name: "overlay-only"},
				{Name: "cli", From: &coreapi.ObjectReference{Kind: "DockerImage", Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:cli"}},
				{Name: "installer"},
			},
		},
	}

	client := fakeclient.NewClientBuilder().WithRuntimeObjects(priv.DeepCopy(), public.DeepCopy()).Build()
	got, err := LocalIntegratedStream(context.Background(), client, "ocp-priv", "5.0")
	if err != nil {
		t.Fatal(err)
	}

	want := &IntegratedStream{
		Tags: []string{"overlay-only", "cli", "installer"},
		TagSources: map[string]coreapi.ObjectReference{
			"overlay-only": {Kind: "DockerImage", Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:overlay"},
			"cli":          {Kind: "DockerImage", Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:cli"},
			"installer": {Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{
				Namespace: "ocp", Name: "5.0", Tag: "installer",
			})},
		},
		ReleaseControllerConfigName: "5.0.0-0.nightly",
		BaseAnnotation:              "ocp:5.0",
	}
	if diff := cmp.Diff(want, got, testhelper.RuntimeObjectIgnoreRvTypeMeta); diff != "" {
		t.Fatalf("diff: %s", diff)
	}
}

func TestLocalIntegratedStreamPublicConfidentiality(t *testing.T) {
	if err := imagev1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}
	public := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "5.1",
			Namespace: "ocp",
			Annotations: map[string]string{
				api.ImageStreamBaseAnnotation: "ocp-priv:5.1",
			},
		},
		Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{Name: "cli"}}},
	}
	client := fakeclient.NewClientBuilder().WithRuntimeObjects(public.DeepCopy()).Build()
	_, err := LocalIntegratedStream(context.Background(), client, "ocp", "5.1")
	if err == nil || !strings.Contains(err.Error(), "confidentiality") {
		t.Fatalf("err=%v, want confidentiality failure", err)
	}
	if strings.Contains(err.Error(), "ocp-priv") {
		t.Fatalf("public error leaked private target: %v", err)
	}
}

func TestLocalIntegratedStreamRelativeTagSourceNamespace(t *testing.T) {
	if err := imagev1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}
	priv := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "5.0.suffix",
			Namespace: "ocp-priv",
			Annotations: map[string]string{
				api.ImageStreamBaseAnnotation: "ocp-priv:5.0",
			},
		},
		Spec: imagev1.ImageStreamSpec{
			Tags: []imagev1.TagReference{{Name: "overlay-only"}},
		},
	}
	base := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Name: "5.0", Namespace: "ocp-priv"},
		Spec: imagev1.ImageStreamSpec{
			Tags: []imagev1.TagReference{{
				Name: "cli",
				From: &coreapi.ObjectReference{Kind: "ImageStreamTag", Name: "shared:cli"},
			}},
		},
	}
	client := fakeclient.NewClientBuilder().WithRuntimeObjects(priv.DeepCopy(), base.DeepCopy()).Build()
	got, err := LocalIntegratedStream(context.Background(), client, "ocp-priv", "5.0.suffix")
	if err != nil {
		t.Fatal(err)
	}
	// Relative IST under ocp-priv is not a usable snapshot import source once
	// namespaced; follow synthesizes the providing hop's Quay float instead.
	ref, ok := got.TagSources["cli"]
	if !ok {
		t.Fatal("missing cli TagSource")
	}
	want := coreapi.ObjectReference{
		Kind: "DockerImage",
		Name: api.QuayImageReference(api.ImageStreamTagReference{
			Namespace: "ocp-priv", Name: "5.0", Tag: "cli",
		}),
	}
	if diff := cmp.Diff(want, ref); diff != "" {
		t.Fatalf("cli TagSource diff: %s", diff)
	}
}

func TestApplyFollowChainIncludesTerminalAtDepthLimit(t *testing.T) {
	if err := imagev1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}
	// Single-hop MVP: start follows terminal; terminal must still contribute tags.
	start := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hop-0",
			Namespace: "ocp-priv",
			Annotations: map[string]string{
				api.ImageStreamBaseAnnotation: "ocp-priv:hop-1",
			},
		},
		Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{Name: "hop-0"}}},
	}
	terminal := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Name: "hop-1", Namespace: "ocp-priv"},
		Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{
			{Name: "hop-1"},
			{Name: "terminal-only"},
		}},
	}
	client := fakeclient.NewClientBuilder().WithRuntimeObjects(start.DeepCopy(), terminal.DeepCopy()).Build()
	got, err := LocalIntegratedStream(context.Background(), client, "ocp-priv", "hop-0")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tag := range got.Tags {
		if tag == "terminal-only" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("terminal hop tags missing from merge: %v", got.Tags)
	}
}

func TestLocalIntegratedStreamArtLatestUsesNumericBaseAnnotation(t *testing.T) {
	if err := imagev1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}
	numeric := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "4.20",
			Namespace: "ocp-arm64-priv",
			Annotations: map[string]string{
				api.ImageStreamBaseAnnotation: "ocp-arm64:4.20",
			},
		},
		Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{Name: "overlay-only"}}},
	}
	artPriv := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Name: "4.20-art-latest-arm64-priv", Namespace: "ocp-arm64-priv"},
		Spec:       imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{Name: "overlay-only"}}},
	}
	artPublic := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Name: "4.20-art-latest-arm64", Namespace: "ocp-arm64"},
		Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{
			{Name: "cli", From: &coreapi.ObjectReference{Kind: "DockerImage", Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:cli"}},
		}},
	}
	// Public numeric exists so follow ocp-arm64:4.20 remaps via ArtLatest.
	publicNumeric := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Name: "4.20", Namespace: "ocp-arm64"},
		Spec:       imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{Name: "rhel-coreos"}}},
	}
	client := fakeclient.NewClientBuilder().WithRuntimeObjects(
		numeric.DeepCopy(), artPriv.DeepCopy(), artPublic.DeepCopy(), publicNumeric.DeepCopy(),
	).Build()
	got, err := LocalIntegratedStream(context.Background(), client, "ocp-arm64-priv", "4.20")
	if err != nil {
		t.Fatal(err)
	}
	if got.BaseAnnotation != "ocp-arm64:4.20" {
		t.Fatalf("BaseAnnotation=%q, want ocp-arm64:4.20", got.BaseAnnotation)
	}
	// Follow remaps ocp-arm64:4.20 through public art-latest for full component tags.
	found := false
	for _, tag := range got.Tags {
		if tag == "cli" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected public art-latest cli tag in merge: %v", got.Tags)
	}
	wantCLI := api.QuayImageReference(api.ImageStreamTagReference{
		Namespace: "ocp-arm64", Name: "4.20-art-latest-arm64", Tag: "cli",
	})
	if ref, ok := got.TagSources["cli"]; !ok || ref.Name != wantCLI {
		t.Fatalf("cli TagSource=%v, want DockerImage %s", got.TagSources["cli"], wantCLI)
	}
}

func TestTagSourceWithProvidingNamespace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ref  coreapi.ObjectReference
		ns   string
		want coreapi.ObjectReference
	}{
		{
			name: "fills ImageStreamTag",
			ref:  coreapi.ObjectReference{Kind: "ImageStreamTag", Name: "shared:cli"},
			ns:   "ocp",
			want: coreapi.ObjectReference{Kind: "ImageStreamTag", Namespace: "ocp", Name: "shared:cli"},
		},
		{
			name: "fills ImageStreamImage",
			ref:  coreapi.ObjectReference{Kind: "ImageStreamImage", Name: "shared@sha256:abc"},
			ns:   "ocp-priv",
			want: coreapi.ObjectReference{Kind: "ImageStreamImage", Namespace: "ocp-priv", Name: "shared@sha256:abc"},
		},
		{
			name: "leaves DockerImage",
			ref:  coreapi.ObjectReference{Kind: "DockerImage", Name: "quay.io/openshift/ci:tag"},
			ns:   "ocp",
			want: coreapi.ObjectReference{Kind: "DockerImage", Name: "quay.io/openshift/ci:tag"},
		},
		{
			name: "keeps existing namespace",
			ref:  coreapi.ObjectReference{Kind: "ImageStreamTag", Namespace: "other", Name: "shared:cli"},
			ns:   "ocp",
			want: coreapi.ObjectReference{Kind: "ImageStreamTag", Namespace: "other", Name: "shared:cli"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tagSourceWithProvidingNamespace(tc.ref, tc.ns)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("diff: %s", diff)
			}
		})
	}
}
