package pipelines

import (
	"testing"

	"sigs.k8s.io/yaml"
)

func specOf(t *testing.T, manifest string) map[string]any {
	t.Helper()
	var spec map[string]any
	if err := yaml.Unmarshal([]byte(manifest), &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

// A Docker Hub image named without its registry goes through the Docker Hub mirror, in an `image`
// field and there alone; an image of another registry, or built from a parameter, keeps its text.
func TestADockerHubImageWithoutItsRegistryGoesThroughTheMirror(t *testing.T) {
	spec := specOf(t, `
params:
  - name: tool
    default: composer:2
steps:
  - { name: official, image: "php:8.4-alpine" }
  - { name: namespaced, image: "cypress/included:14.4.0" }
  - { name: explicit, image: "docker.io/library/golang:1.27" }
  - { name: port, image: "registry-tekton:5000/cnous-mse/portal:1.0.0" }
  - { name: local, image: "localhost/tool:1" }
  - { name: other, image: "gcr.io/go-containerregistry/crane/debug:v0.20.3" }
  - { name: parameter, image: "$(params.image)" }
`)
	mirrors := []ImageMirror{
		{Registry: "docker.io", Mirror: "reg.example.org/proxy_cache"},
		{Registry: "ghcr.io", Mirror: "reg.example.org/ghcr"},
	}

	mirrorImages(spec, mirrors)

	expected := map[string]string{
		"official":   "reg.example.org/proxy_cache/library/php:8.4-alpine",
		"namespaced": "reg.example.org/proxy_cache/cypress/included:14.4.0",
		"explicit":   "reg.example.org/proxy_cache/library/golang:1.27",
		"port":       "registry-tekton:5000/cnous-mse/portal:1.0.0",
		"local":      "localhost/tool:1",
		"other":      "gcr.io/go-containerregistry/crane/debug:v0.20.3",
		"parameter":  "$(params.image)",
	}
	for _, raw := range spec["steps"].([]any) {
		step := raw.(map[string]any)
		if want := expected[step["name"].(string)]; step["image"] != want {
			t.Errorf("%s: image = %v, expected %s", step["name"], step["image"], want)
		}
	}
	if got := spec["params"].([]any)[0].(map[string]any)["default"]; got != "composer:2" {
		t.Errorf("parameter default = %v: outside an image field, a value is not read as an image", got)
	}
}

// Without a Docker Hub mirror, an image named without its registry keeps its text: nothing is
// rewritten for a mirror nobody declared.
func TestWithoutADockerHubMirrorTheImageKeepsItsText(t *testing.T) {
	spec := specOf(t, `steps: [{ name: official, image: "php:8.4-alpine" }]`)

	mirrorImages(spec, []ImageMirror{{Registry: "ghcr.io", Mirror: "reg.example.org/ghcr"}})

	if got := spec["steps"].([]any)[0].(map[string]any)["image"]; got != "php:8.4-alpine" {
		t.Errorf("image = %v, expected untouched", got)
	}
}
