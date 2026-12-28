package main

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"
)

func TestLoadOpenshiftPrivWhitelist(t *testing.T) {
	data := []byte(`whitelist:
  openshift:
  - hive
  - release
  os-observability:
  - redhat-opentelemetry-collector
`)
	got, err := loadOpenshiftPrivWhitelist(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := sets.New("openshift/hive", "openshift/release", "os-observability/redhat-opentelemetry-collector")
	if !got.Equal(want) {
		t.Fatalf("got %v, want %v", sets.List(got), sets.List(want))
	}
}
