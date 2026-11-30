package pipelines

import "strings"

// ImageMirror sends the images of one registry through another, a pull-through cache: with
// `ghcr.io` mirrored by `registry.example.org/ghcr`, `ghcr.io/org/tool:v1` is pulled as
// `registry.example.org/ghcr/org/tool:v1`.
type ImageMirror struct {
	Registry string
	Mirror   string
}

// dockerHub is the registry a reference without one names, as the container runtime reads it:
// `php:8.4` is `docker.io/library/php:8.4`, `cypress/included:14` is `docker.io/cypress/included:14`.
const dockerHub = "docker.io"

// mirrorImages rewrites every string of a definition's spec that is a reference to an image of a
// mirrored registry.
//
// Every string, and not only the `image` fields: an image also travels as a parameter's value or
// default (`gitInitImage`), and nothing in a parameter says that it names one. A reference is the
// whole string, so a script that mentions a registry keeps its text.
//
// An `image` field may also name a Docker Hub image without its registry (`php:8.4-alpine`): there
// alone, where the string can only be an image, it is read as Docker Hub's, and goes through a
// `docker.io` mirror. Anywhere else, `composer:2` could be any value.
func mirrorImages(value any, mirrors []ImageMirror) any {
	switch typed := value.(type) {
	case string:
		return mirrored(typed, mirrors)
	case map[string]any:
		for key, entry := range typed {
			if image, ok := entry.(string); ok && key == "image" {
				typed[key] = mirroredImage(image, mirrors)
				continue
			}
			typed[key] = mirrorImages(entry, mirrors)
		}
	case []any:
		for index, entry := range typed {
			typed[index] = mirrorImages(entry, mirrors)
		}
	}
	return value
}

// mirrored is the reference through the mirror of its registry, or the reference itself.
func mirrored(reference string, mirrors []ImageMirror) string {
	for _, mirror := range mirrors {
		if rest, ok := strings.CutPrefix(reference, mirror.Registry+"/"); ok {
			return mirror.Mirror + "/" + rest
		}
	}
	return reference
}

// mirroredImage is an `image` field through its mirror, a Docker Hub image named without its
// registry included. An image no mirror covers keeps its text, qualified or not.
func mirroredImage(image string, mirrors []ImageMirror) string {
	qualified := withRegistry(image)
	if rewritten := mirrored(qualified, mirrors); rewritten != qualified {
		return rewritten
	}
	return image
}

// withRegistry names the registry a reference implies. A first segment with a dot or a port, or
// `localhost`, is a registry; otherwise the image is Docker Hub's, its official images under
// `library/`. A reference built from a parameter (`$(params.image)`) is left as it is: its value is
// only known at run time.
func withRegistry(reference string) string {
	if reference == "" || strings.Contains(reference, "$(") {
		return reference
	}
	first, _, found := strings.Cut(reference, "/")
	if !found {
		return dockerHub + "/library/" + reference
	}
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return reference
	}
	return dockerHub + "/" + reference
}
