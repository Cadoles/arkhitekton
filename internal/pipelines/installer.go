package pipelines

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

/*
 * Installing the reference resources.
 *
 * The same ownership rule as the deploy-key secrets, for the same reason: the dashboard installs
 * only what it **names**, marks what it owns, and **never adopts** what already exists.
 *
 * Here the rule has a happy consequence rather than a constraint. On a cluster where a pipelines
 * repository has already installed `php-unit-tests`, the dashboard sees that the name is taken and
 * withdraws: it does not overwrite a definition someone else maintains, and does not conflict
 * with the kustomization that reapplies it.
 *
 * This mechanism therefore serves **autonomy**: a fresh instance, with no pre-existing pipeline
 * repository, receives what it needs to build and test. An instance that has one keeps its own.
 */

// ManagedBy marks the resources the dashboard owns.
const ManagedBy = "arkhitekton"

// PluginLabel names, on a definition the dashboard owns, the plugin that ships it.
const PluginLabel = "arkhitekton/plugin"

// Outcome says what an installation produced, resource by resource.
type Outcome struct {
	// Installed names what was created.
	Installed []string
	// Skipped names what already existed and does not belong to the dashboard. Not an error: it is
	// the refusal to adopt, and operations must be able to read it without taking it for an outage.
	Skipped []string
	// Updated names what was replaced — resources the dashboard had installed, whose definition
	// changed with its version.
	Updated []string
}

// Installer puts the plugins' Tekton definitions into the cluster.
type Installer struct {
	dynamic   dynamic.Interface
	mapper    meta.RESTMapper
	namespace string
	mirrors   []ImageMirror
}

func NewInstaller(client dynamic.Interface, mapper meta.RESTMapper, namespace string) *Installer {
	return &Installer{dynamic: client, mapper: mapper, namespace: namespace}
}

// WithImageMirrors has the definitions it installs pull the images of these registries through
// their mirrors.
func (i *Installer) WithImageMirrors(mirrors []ImageMirror) *Installer {
	i.mirrors = mirrors
	return i
}

// InstallResources puts the given definitions in place.
//
// Idempotent: called again at start-up and at every pass of the loop, it rewrites only what
// belongs to it and leaves the rest untouched.
func (i *Installer) InstallResources(ctx context.Context, resources []Resource) (Outcome, error) {
	var outcome Outcome
	var problems []error
	for _, resource := range resources {
		switch state, err := i.apply(ctx, resource); {
		case err != nil:
			// A failed resource does not stop the others: a half-installed library is better than none, and
			// what is missing is read in the log rather than in a pipeline that cannot be found.
			problems = append(problems, err)
		case state == "installed":
			outcome.Installed = append(outcome.Installed, resource.Name)
		case state == "updated":
			outcome.Updated = append(outcome.Updated, resource.Name)
		default:
			outcome.Skipped = append(outcome.Skipped, resource.Name)
		}
	}
	return outcome, errors.Join(problems...)
}

// apply puts a resource in place and says what became of it.
func (i *Installer) apply(ctx context.Context, resource Resource) (string, error) {
	object := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(resource.Manifest, object); err != nil {
		return "", fmt.Errorf("manifeste %q illisible: %w", resource.Name, err)
	}

	object.SetNamespace(i.namespace)
	if spec, ok := object.Object["spec"]; ok && len(i.mirrors) > 0 {
		object.Object["spec"] = mirrorImages(spec, i.mirrors)
	}
	labels := object.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels["app.kubernetes.io/managed-by"] = ManagedBy
	if resource.Plugin != "" {
		labels[PluginLabel] = resource.Plugin
	}
	object.SetLabels(labels)

	client, err := i.resourceFor(object)
	if err != nil {
		return "", err
	}

	_, err = client.Create(ctx, object, metav1.CreateOptions{})
	if err == nil {
		return "installed", nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("installing %s %q: %w", resource.Kind, resource.Name, err)
	}

	// The name is taken. Unlike secrets, here the object can be **read** to know whom it belongs to:
	// a Pipeline is not a secret, and the RBAC already grants reading it in order to validate the
	// catalogue at start-up.
	existing, err := client.Get(ctx, object.GetName(), metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading %s %q: %w", resource.Kind, resource.Name, err)
	}
	if existing.GetLabels()["app.kubernetes.io/managed-by"] != ManagedBy {
		// The refusal to adopt. A pipelines repository may maintain this definition, and overwriting
		// it would make it diverge from its repository at every start-up.
		return "skipped", nil
	}

	// Ours: it follows the binary's version, and replacing it is what makes a dashboard update update
	// its pipelines.
	object.SetResourceVersion(existing.GetResourceVersion())
	if _, err := client.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
		return "", fmt.Errorf("updating %s %q: %w", resource.Kind, resource.Name, err)
	}
	return "updated", nil
}

// Prune withdraws the definitions the dashboard installed that kept refuses, and returns their names:
// those of a plugin no longer carried, or no longer shipped by the plugin's version in force. Only
// what carries both its own mark and a plugin's label is considered: a definition someone else
// maintains is never touched, as at installation.
//
// A run already started keeps going: Tekton copied the definition into it when it started.
func (i *Installer) Prune(ctx context.Context, kept func(plugin, kind, name string) bool) ([]string, error) {
	var withdrawn []string
	var problems []error
	for _, kind := range []string{"Pipeline", "Task"} {
		mapping, err := i.mapper.RESTMapping(schema.GroupKind{Group: "tekton.dev", Kind: kind})
		if err != nil {
			return withdrawn, fmt.Errorf("the CRD %s.tekton.dev is missing from the cluster: %w", kind, err)
		}
		client := i.dynamic.Resource(mapping.Resource).Namespace(i.namespace)
		list, err := client.List(ctx, metav1.ListOptions{
			LabelSelector: "app.kubernetes.io/managed-by=" + ManagedBy + "," + PluginLabel,
		})
		if err != nil {
			return withdrawn, fmt.Errorf("listing the %ss: %w", kind, err)
		}
		for _, object := range list.Items {
			if kept(object.GetLabels()[PluginLabel], kind, object.GetName()) {
				continue
			}
			if err := client.Delete(ctx, object.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				problems = append(problems, fmt.Errorf("withdrawing %s %q: %w", kind, object.GetName(), err))
				continue
			}
			withdrawn = append(withdrawn, object.GetName())
		}
	}
	return withdrawn, errors.Join(problems...)
}

// resourceFor resolves an object's kind to its endpoint.
//
// By discovery and not by a hard-coded table: Tekton served `v1beta1` then `v1`, and hard-coding
// one would fail the installation on half the installations with a message that does not name the
// cause — the same reason as for the Flux client.
func (i *Installer) resourceFor(object *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
	gvk := object.GroupVersionKind()
	mapping, err := i.mapper.RESTMapping(schema.GroupKind{Group: gvk.Group, Kind: gvk.Kind})
	if err != nil {
		return nil, fmt.Errorf("the CRD %s.%s is missing from the cluster: %w", gvk.Kind, gvk.Group, err)
	}
	return i.dynamic.Resource(mapping.Resource).Namespace(i.namespace), nil
}
