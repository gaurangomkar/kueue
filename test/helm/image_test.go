/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package helm

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	"sigs.k8s.io/yaml"
)

// Paths of the image tags that hack/helm-chart-package.sh sets in each chart.
var imageTagPaths = map[string][][]string{
	"kueue": {
		{"controllerManager", "manager", "image", "tag"},
		{"kueueViz", "backend", "image", "tag"},
		{"kueueViz", "frontend", "image", "tag"},
	},
	"kueue-populator":        {{"kueuePopulator", "image", "tag"}},
	"kueue-priority-booster": {{"kueuePriorityBooster", "image", "tag"}},
}

// packaged returns the chart as hack/helm-chart-package.sh packages it for
// appVersion: the image tags are empty, and the chart and its Kueue
// dependency carry appVersion.
func packaged(build chartBuilder, appVersion string) chartBuilder {
	return withImageTags(build, appVersion, "")
}

// tagged returns the chart as packaged before the image tags were left empty:
// the tags are set to appVersion in the chart's values.
func tagged(build chartBuilder, appVersion string) chartBuilder {
	return withImageTags(build, appVersion, appVersion)
}

func withImageTags(build chartBuilder, appVersion, tag string) chartBuilder {
	return func(t *testing.T) *chart.Chart {
		t.Helper()
		c := build(t)
		setImageTags(t, c, c.Values, appVersion, tag)
		for _, dep := range c.Dependencies() {
			setImageTags(t, dep, dep.Values, appVersion, tag)
		}
		return c
	}
}

func setImageTags(t *testing.T, c *chart.Chart, values any, appVersion, tag string) {
	t.Helper()
	c.Metadata.AppVersion = appVersion
	m, ok := values.(map[string]any)
	if !ok {
		t.Fatalf("Values for chart %s are %T, want a map", c.Name(), values)
	}
	for _, path := range imageTagPaths[c.Name()] {
		parent := m
		for _, key := range path[:len(path)-1] {
			next, ok := parent[key].(map[string]any)
			if !ok {
				next = map[string]any{}
				parent[key] = next
			}
			parent = next
		}
		parent[path[len(path)-1]] = tag
	}
}

func boosterChart(t *testing.T) *chart.Chart {
	t.Helper()
	c := loadChart(t, boosterDir)
	c.SetDependencies(kueueChart(t))
	return c
}

func TestImageTags(t *testing.T) {
	const (
		manager   = "kueue-controller-manager"
		backend   = "kueue-kueueviz-backend"
		frontend  = "kueue-kueueviz-frontend"
		populator = "kueue-kueue-populator"
		booster   = "kueue-kueue-priority-booster"
	)
	cases := map[string]struct {
		steps []step
		want  map[string]string
	}{
		"--reuse-values moves to the new chart's images": {
			steps: []step{
				install(packaged(kueueChart, "v0.20.5"), `enableKueueViz: true`),
				reuseValues(packaged(kueueChart, "v0.20.6"), ""),
			},
			want: map[string]string{manager: "v0.20.6", backend: "v0.20.6", frontend: "v0.20.6"},
		},
		"--reuse-values keeps an image tag set by the user": {
			steps: []step{
				install(packaged(kueueChart, "v0.20.5"), `controllerManager: {manager: {image: {tag: v0.20.4}}}`),
				reuseValues(packaged(kueueChart, "v0.20.6"), ""),
			},
			want: map[string]string{manager: "v0.20.4"},
		},
		"--reuse-values moves the Populator and its Kueue dependency to the new images": {
			steps: []step{
				install(packaged(populatorChart, "v0.20.5"), `kueue: {enabled: true}`),
				reuseValues(packaged(populatorChart, "v0.20.6"), ""),
			},
			want: map[string]string{manager: "v0.20.6", populator: "v0.20.6"},
		},
		"--reuse-values moves the Priority Booster and its Kueue dependency to the new images": {
			steps: []step{
				install(packaged(boosterChart, "v0.20.5"), `kueue: {enabled: true}`),
				reuseValues(packaged(boosterChart, "v0.20.6"), ""),
			},
			want: map[string]string{manager: "v0.20.6", booster: "v0.20.6"},
		},
		"--reuse-values from a chart with tags in its values keeps the old image": {
			steps: []step{
				install(tagged(kueueChart, "v0.20.5"), ""),
				reuseValues(packaged(kueueChart, "v0.20.6"), ""),
			},
			want: map[string]string{manager: "v0.20.5"},
		},
		"--reset-then-reuse-values from a chart with tags in its values moves to the new image": {
			steps: []step{
				install(tagged(kueueChart, "v0.20.5"), ""),
				resetThenReuseValues(packaged(kueueChart, "v0.20.6"), ""),
			},
			want: map[string]string{manager: "v0.20.6"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := newActionConfig()
			var manifest string
			for _, s := range tc.steps {
				rel, err := run(t, cfg, s)
				if err != nil {
					t.Fatalf("Running %v with values %q: %v", s.command, s.values, err)
				}
				manifest = rel.Manifest
			}
			tags := imageTags(t, manifest)
			got := map[string]string{}
			for deployment := range tc.want {
				got[deployment] = tags[deployment]
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected image tags (-want,+got):\n%s", diff)
			}
		})
	}
}

// imageTags returns the image tag of the first container of each rendered
// Deployment, keyed by Deployment name.
func imageTags(t *testing.T, manifest string) map[string]string {
	t.Helper()
	tags := map[string]string{}
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var d struct {
			Kind     string
			Metadata struct{ Name string }
			Spec     struct {
				Template struct {
					Spec struct {
						Containers []struct{ Image string }
					}
				}
			}
		}
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatalf("Parsing a rendered manifest: %v", err)
		}
		if d.Kind != "Deployment" || len(d.Spec.Template.Spec.Containers) == 0 {
			continue
		}
		image := d.Spec.Template.Spec.Containers[0].Image
		tags[d.Metadata.Name] = image[strings.LastIndex(image, ":")+1:]
	}
	return tags
}
