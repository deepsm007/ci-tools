package configresolver

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/sirupsen/logrus"

	coreapi "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
)

// Single-hop MVP matches ART patterns (suffix → art-latest/public, or
// ocp-priv/X.Y → ocp:X.Y). Multi-hop can land later without changing callers.
const maxFollowDepth = 1

// namespace:name, matching the DPTP-5678 imagestream follow form.
var imagestreamFollowValue = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?:[a-z0-9]+(?:[._-][a-z0-9]+)*$`)

// Public jobs may only follow into these namespaces.
var publicFollowNamespaces = sets.New(
	"ocp",
	"origin",
	"ocp-arm64",
	"ocp-ppc64le",
	"ocp-s390x",
	"ocp-multi",
)

type followTarget struct {
	namespace string
	name      string
}

func isPrivateNamespace(ns string) bool {
	return strings.HasSuffix(ns, "-priv") || ns == "ocp-private"
}

func publicFollowAllowed(ns string) bool {
	return publicFollowNamespaces.Has(ns)
}

// parseFollowValue interprets the /base annotation.
// Imagestream form is namespace:name. Values containing "/" are payload pullspecs
// (not implemented in this first cut — fail closed with a clear error).
func parseFollowValue(raw string) (*followTarget, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, nil
	}
	if strings.Contains(value, "/") {
		return nil, fmt.Errorf("payload follow targets are not supported yet")
	}
	if !imagestreamFollowValue.MatchString(value) {
		return nil, fmt.Errorf("invalid imagestream follow value")
	}
	ns, name, ok := strings.Cut(value, ":")
	if !ok || ns == "" || name == "" {
		return nil, fmt.Errorf("invalid imagestream follow value")
	}
	return &followTarget{namespace: ns, name: name}, nil
}

func streamKey(ns, name string) string {
	return ns + "/" + name
}

func tagSourcesAreResolverQuayFloats(sources map[string]coreapi.ObjectReference) bool {
	if len(sources) == 0 {
		return false
	}
	for _, ref := range sources {
		if ref.Kind != "DockerImage" || ref.Name == "" {
			return false
		}
		if !strings.Contains(ref.Name, "quay-proxy.ci.openshift.org/") && !strings.Contains(ref.Name, api.QCIAPPCIDomain+"/") {
			return false
		}
	}
	return true
}

// loadStreamForFollow returns an IntegratedStream for ns/name without recursively
// following annotations. Numeric arch targets resolve through art-latest when
// present (same as LocalIntegratedStream). resolvedName is the imagestream that
// was actually loaded.
func loadStreamForFollow(ctx context.Context, client ctrlruntimeclient.Client, ns, name string) (*IntegratedStream, string, error) {
	if artLatest, ok := ArtLatestStreamName(ns, name); ok {
		is := &imagev1.ImageStream{}
		if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: ns, Name: artLatest}, is); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, "", fmt.Errorf("failed to get image stream %s/%s: %w", ns, artLatest, err)
			}
			logrus.WithField("namespace", ns).WithField("requested", name).WithField("artLatest", artLatest).
				Warn("Base chain: ART art-latest stream not found; falling back to numeric hop")
		} else {
			stream, err := integratedStreamFromImageStream(ns, artLatest, is)
			if err != nil {
				return nil, "", err
			}
			stream.TagSources = quayTagSources(ns, artLatest, stream.Tags)
			return stream, artLatest, nil
		}
	}

	is := &imagev1.ImageStream{}
	if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: ns, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			logrus.Infof("Base chain: imagestream %s/%s: missing", ns, name)
			return &IntegratedStream{Missing: true}, name, nil
		}
		return nil, "", fmt.Errorf("failed to get image stream %s/%s: %w", ns, name, err)
	}
	stream, err := integratedStreamFromImageStream(ns, name, is)
	if err != nil {
		return nil, "", err
	}
	if _, ok := ArtLatestStreamName(ns, name); ok {
		stream.TagSources = nil
	}
	return stream, name, nil
}

// applyFollowChain walks com.redhat.testplatform.openshift/base links from the
// starting stream and merges tags first-wins. Public starts may only follow into
// known public namespaces. Logging uses the greppable "Base chain" prefix.
func applyFollowChain(ctx context.Context, client ctrlruntimeclient.Client, startNS, startName string, start *IntegratedStream) (*IntegratedStream, error) {
	if start == nil {
		return nil, fmt.Errorf("nil start stream for %s/%s", startNS, startName)
	}

	type hop struct {
		ns, name string
		stream   *IntegratedStream
	}
	var chain []hop
	visited := map[string]int{}
	publicStart := !isPrivateNamespace(startNS)

	if strings.TrimSpace(start.BaseAnnotation) == "" {
		// No follow: keep resolver Quay floats (art-latest); drop Spec-derived
		// TagSources so unannotated non-official streams keep importing via Quay.
		if start.TagSources != nil && !tagSourcesAreResolverQuayFloats(start.TagSources) {
			out := *start
			out.TagSources = nil
			return &out, nil
		}
		return start, nil
	}

	if publicStart {
		logrus.Infof("Base chain [%s/%s]: start; following base annotation", startNS, startName)
	} else {
		logrus.Infof("Base chain [%s/%s]: start; base annotation %q", startNS, startName, start.BaseAnnotation)
	}

	ns, name := startNS, startName
	stream := start
	for i := 0; i < maxFollowDepth; i++ {
		key := streamKey(ns, name)
		if prev, ok := visited[key]; ok {
			logrus.Warnf("Base chain [%s/%s] #%d imagestream %s: stop: already visited #%d", startNS, startName, i+1, key, prev+1)
			break
		}
		visited[key] = i
		chain = append(chain, hop{ns: ns, name: name, stream: stream})

		raw := stream.BaseAnnotation
		if strings.TrimSpace(raw) == "" {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s: found, %d tags; end: no annotation",
				startNS, startName, i+1, key, len(stream.Tags))
			break
		}

		target, err := parseFollowValue(raw)
		if err != nil {
			if publicStart {
				return nil, fmt.Errorf("Base chain: fail: invalid annotation on link #%d", i+1)
			}
			return nil, fmt.Errorf("Base chain: fail: invalid annotation on %s: %w", key, err)
		}
		if target == nil {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s: found, %d tags; end: no annotation",
				startNS, startName, i+1, key, len(stream.Tags))
			break
		}

		if publicStart && !publicFollowAllowed(target.namespace) {
			return nil, fmt.Errorf("Base chain: fail: confidentiality (link #%d is not permitted for public jobs)", i+2)
		}

		if publicStart {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s: found, %d tags; follow link #%d",
				startNS, startName, i+1, key, len(stream.Tags), i+2)
		} else {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s: found, %d tags; base annotation %q → imagestream %s/%s: follow",
				startNS, startName, i+1, key, len(stream.Tags), raw, target.namespace, target.name)
		}

		next, resolvedName, err := loadStreamForFollow(ctx, client, target.namespace, target.name)
		if err != nil {
			return nil, err
		}
		ns, name, stream = target.namespace, resolvedName, next
		if next.Missing {
			logrus.Infof("Base chain [%s/%s] #%d imagestream %s/%s: missing; end: missing",
				startNS, startName, i+2, target.namespace, resolvedName)
			chain = append(chain, hop{ns: target.namespace, name: resolvedName, stream: next})
			break
		}
		// Last allowed hop: include the terminal stream. Fail only if it still
		// points further (would need another iteration beyond maxFollowDepth).
		if i == maxFollowDepth-1 {
			if strings.TrimSpace(next.BaseAnnotation) != "" {
				return nil, fmt.Errorf("Base chain: fail: follow chain too deep")
			}
			chain = append(chain, hop{ns: target.namespace, name: resolvedName, stream: next})
			break
		}
	}

	merged := &IntegratedStream{
		Missing:                     start.Missing,
		BaseAnnotation:              start.BaseAnnotation,
		ReleaseControllerConfigName: start.ReleaseControllerConfigName,
		TagSources:                  map[string]coreapi.ObjectReference{},
	}
	contributed := make([]int, len(chain))
	seen := map[string]struct{}{}
	for idx, h := range chain {
		if h.stream == nil {
			continue
		}
		if merged.ReleaseControllerConfigName == "" && h.stream.ReleaseControllerConfigName != "" {
			merged.ReleaseControllerConfigName = h.stream.ReleaseControllerConfigName
		}
		for _, tag := range h.stream.Tags {
			if _, ok := seen[tag]; ok {
				continue
			}
			seen[tag] = struct{}{}
			merged.Tags = append(merged.Tags, tag)
			contributed[idx]++
			if ref, ok := h.stream.TagSources[tag]; ok {
				ref = tagSourceWithProvidingNamespace(ref, h.ns)
				if api.UsableImageStreamTagImportSource(&ref) {
					merged.TagSources[tag] = ref
					continue
				}
			}
			merged.TagSources[tag] = coreapi.ObjectReference{
				Kind: "DockerImage",
				Name: api.QuayImageReference(api.ImageStreamTagReference{
					Namespace: h.ns,
					Name:      h.name,
					Tag:       tag,
				}),
			}
		}
		logrus.Infof("Base chain [%s/%s] summary #%d %s/%s: contributed %d",
			startNS, startName, idx+1, h.ns, h.name, contributed[idx])
	}
	if len(merged.TagSources) == 0 {
		merged.TagSources = nil
	}
	logrus.Infof("Base chain [%s/%s] total: %d tags", startNS, startName, len(merged.Tags))
	return merged, nil
}
