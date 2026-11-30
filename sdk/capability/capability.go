// Package capability describes what a plugin brings: typed capabilities, and for pipelines, the
// Tekton definitions, what they publish, what they need and how their runs are read.
//
// A plugin offers; the operator's catalogue instantiates; a project's plan composes. This package
// is the first of the three. It says nothing about service accounts or secret names: a capability
// declares a [Need], and only the operator decides what satisfies it.
//
// This package imports only the other contract packages, facts and parse.
package capability

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Cadoles/arkhitekton/sdk/facts"
	"github.com/Cadoles/arkhitekton/sdk/parse"
)

// Kind is what a capability is. It qualifies a capability, not a plugin: one plugin may bring a
// pipeline and a tracker.
type Kind string

const (
	KindPipeline Kind = "pipeline"
	KindTracker  Kind = "tracker"
	KindForge    Kind = "forge"
	KindModule   Kind = "module"
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// ValidName says whether a plugin ID or a capability name is lower case, digits and inner dashes.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// Ref names a capability within its plugin: `php/unit-tests`. Qualified, so that two plugins cannot
// collide.
type Ref struct {
	Plugin string
	Name   string
}

// ParseRef reads `plugin/name`.
func ParseRef(raw string) (Ref, error) {
	plugin, name, found := strings.Cut(strings.TrimSpace(raw), "/")
	ref := Ref{Plugin: plugin, Name: name}
	if !found {
		return Ref{}, fmt.Errorf("capability %q: expected plugin/name", raw)
	}
	if err := ref.Validate(); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

// Validate checks both segments: lower case, digits and inner dashes.
func (r Ref) Validate() error {
	if !namePattern.MatchString(r.Plugin) || !namePattern.MatchString(r.Name) {
		return fmt.Errorf("capability %q: lower case, digits and dashes only", r.String())
	}
	return nil
}

func (r Ref) String() string { return r.Plugin + "/" + r.Name }

// Slug is the ref as a Kubernetes name segment, where `/` is not allowed.
func (r Ref) Slug() string { return r.Plugin + "-" + r.Name }

// LabelValue is the ref as a Kubernetes label value, where `/` is not allowed either. A dot, not a
// dash: `php-unit.tests` and `php.unit-tests` must not both read `php-unit-tests`.
func (r Ref) LabelValue() string { return r.Plugin + "." + r.Name }

// Plugin is what a plugin declares and brings.
type Plugin struct {
	ID string
	// Version changes whenever interpretation changes. It is recorded on every stored result, and a
	// replay refuses to read a run with another version than the one that read it first.
	Version string
	// APIVersion is the version of the sdk the plugin was built against (sdk.APIVersion).
	APIVersion string
	Label      string
	// Summary says what the plugin does, in one sentence, on the administration screen.
	Summary string
	// Global lists the instance settings, which serve as defaults.
	Global []Field
	// Project lists the settings a project may set or override. Empty does not preclude
	// PerProject: a plugin can be chosen per project with nothing to configure.
	Project []Field
	// PerProject says a project decides whether this plugin is enabled. False for what necessarily
	// holds for the whole instance, where a switch would do nothing.
	PerProject bool
	// Mandatory marks a plugin the dashboard cannot work without: it cannot be switched off.
	Mandatory bool
	// Events lists the facts this plugin observes.
	Events []EventSpec
	// Actions lists the steps this plugin can carry out.
	Actions []ActionSpec
	// Capabilities lists what the dashboard implements on the plugin's behalf: a module.
	Capabilities []Header
	Pipelines    []Pipeline
	Tracker      TrackerCapability
	Forge        ForgeCapability
	Probes       []Probe
	// Webhook receives what a source pushes. Nil for a plugin that only polls.
	Webhook *Webhook
	// Executor carries out the declared Actions. Required when there are any.
	Executor ActionExecutor
	// DefaultBuild proposes the build steps of a project that declares no automation yet, from its
	// slug and the plugin's settings resolved for it. Nil, or nothing returned: the plugin builds
	// nothing by default, and the project declares its steps in its plan.
	DefaultBuild func(slug string, settings map[string]string) []DefaultStep
}

// DefaultStep is a build step a plugin proposes.
type DefaultStep struct {
	// Pipeline names one of the plugin's pipelines, `build`.
	Pipeline string
	// Label names the step, and what it publishes in the following stages:
	// `{artifacts.<label>.image}`.
	Label  string
	Params map[string]string
}

// Pipeline is a pipeline capability.
type Pipeline struct {
	Name  string
	Label string
	Spec  PipelineSpec
	// A pipeline that produces results reads its runs one way, and only one: Interpreter or
	// Reading.
	//
	// Interpreter reads the runs in code: compiled with the dashboard, or an installed plugin's
	// program the dashboard asks.
	Interpreter Interpreter
	// Reading declares how the runs are read, as YAML the dashboard executes: see the declare
	// package for what it says.
	Reading []byte
}

// Product is what a pipeline leaves behind.
type Product string

const (
	ProductImage   Product = "image"
	ProductResults Product = "results"
	// ProductBinary: the pipeline publishes files to download, binaries for instance, kept with the
	// release that built them.
	ProductBinary Product = "binary"
	ProductNone   Product = "none"
)

// PipelineSpec is what the pipeline is, independently of who runs it.
type PipelineSpec struct {
	// PipelineRef is the Tekton Pipeline's name.
	PipelineRef string
	// Manifests are the Pipeline and its Tasks, installed by the dashboard. Empty when the operator
	// provides them.
	Manifests []Manifest
	// ExternalTasks are Tasks the pipeline uses without bringing them; their presence is checked.
	ExternalTasks []string
	Params        map[string]Param
	Workspaces    []Workspace
	Artifacts     []Artifact
	Needs         []Need
	Produces      []Product
	// Verification is the default: a successful build chains this pipeline. The catalogue may
	// override it.
	Verification bool
	// Exclusive runs one at a time by default.
	Exclusive bool
	// Lock names what the pipeline holds while it runs, shared with the plugin's other pipelines
	// declaring it: two pipelines deploying into one namespace never run together. The dashboard
	// prefixes it with the plugin's id.
	Lock string
	// ObservedPipelines are Tekton Pipelines whose runs this capability reads although the dashboard
	// did not launch them.
	ObservedPipelines []string
	// Group is where the pipeline's results are shown before any is read: a step announced in a
	// plan has a place on screen from the start. The interpreter decides the group of what it reads.
	Group string
	// Promote says how a release produced from another carries what this pipeline built, without
	// building it again: a re-tag for an image. Nil: such a release builds it again, on the same
	// commit, under its own tag.
	Promote *Promotion
}

// Promotion is a pipeline of the same plugin, run once per image a build step published.
type Promotion struct {
	// Pipeline names it, `retag`.
	Pipeline string
	// Params are what the promotion step declares. `{artifact.name}` is the image's short name;
	// the tags are the run's, through the parameters' suggestions.
	Params map[string]string
}

// Manifest is a Tekton definition shipped with the plugin.
type Manifest struct {
	Kind string
	Name string
	YAML []byte
}

// ParamSource says who gives a parameter its value.
type ParamSource string

const (
	// ParamInput: given at launch, by a plan step or a person.
	ParamInput ParamSource = "input"
	// ParamBinding: read from the operator's configuration, under the key the catalogue binds.
	ParamBinding ParamSource = "binding"
	// ParamLiteral: fixed by the capability.
	ParamLiteral ParamSource = "literal"
)

// Param describes a Pipeline parameter.
type Param struct {
	Source ParamSource
	// DefaultKey is the configuration key read when the catalogue binds none.
	DefaultKey string
	// Overridable lets a step's non-empty value replace a binding's: a pull request naming the
	// branch of a repository its tests deploy, for instance.
	Overridable bool
	Value       string
	Required    bool
	Suggest     string
	Image       string
	Label       string
	Help        string
	Placeholder string
}

// Workspace is a Pipeline workspace. Exactly one source.
type Workspace struct {
	Name string
	// Need is set for a secret-backed workspace: the operator binds the secret to the need.
	Need NeedName
	// Volume asks for a claim per run. The operator chooses its storage class and may resize it.
	Volume   *Volume
	EmptyDir bool
	// ConfigMap asks for data the operator owns, mounted read-only.
	ConfigMap *ConfigMapWorkspace
}

// Volume is a claim created for each run.
type Volume struct {
	// Storage is the default size, `1Gi`.
	Storage string
}

// ConfigMapWorkspace asks for a ConfigMap the operator owns, which the pipeline reads.
//
// # Why not a need
//
// A [Need] is a privilege, and its set is closed so that the operator reads from the name alone
// what granting it means. Mounting a ConfigMap grants nothing: the dashboard binds it as a volume
// and the run's service account never reads it. Adding "a policy" to the set of privileges would
// make that set grow with every kind of data a pipeline reads, and each new name would say less
// about what it grants.
//
// # What it is for
//
// What a plugin must not carry: security policies, severity scales, rule sets. They belong to the
// operator, they change without publishing a plugin, and the capability only declares that it
// expects them.
type ConfigMapWorkspace struct {
	// Reason tells the operator what to bind, for the same purpose as [Need.Reason]: a binding is
	// their act, and they must be able to make it without reading the pipeline.
	Reason string
}

// ArtifactFormat says how an artifact is packed.
type ArtifactFormat string

const (
	FormatFile    ArtifactFormat = "file"
	FormatArchive ArtifactFormat = "archive"
)

// Artifact is something the pipeline uploads to the presigned URL it is given.
type Artifact struct {
	Name string
	// Param receives the presigned URL.
	Param string
	// Object is the object's name under the run's prefix.
	Object  string
	Format  ArtifactFormat
	Members []Member
}

// Member says how to read a file of an artifact. Match is a path pattern inside the archive, or the
// file's own name.
type Member struct {
	Match  string
	Parser parse.ID
	Tool   string
	// MediaType is the type of a member kept by [parse.Attach]. Empty, the host infers it from the
	// name, then from the content.
	MediaType string
}

// NeedName is a privilege a pipeline requires. The set is closed: the operator must be able to
// read, from the name alone, what granting it means.
type NeedName string

const (
	NeedSourceRead    NeedName = "source-read"
	NeedRegistryPull  NeedName = "registry-pull"
	NeedRegistryPush  NeedName = "registry-push"
	NeedClusterDeploy NeedName = "cluster-deploy"
	// NeedModelAccess is a secret holding a model provider's address and credentials. Granting it
	// lets the run spend on that provider and send it what the run reads.
	NeedModelAccess NeedName = "model-access"
	// NeedForgeRead is a secret holding a forge token that reads pull requests and issues, never
	// one that writes.
	NeedForgeRead NeedName = "forge-read"
)

// Need is a privilege a pipeline declares, with why it needs it.
type Need struct {
	Name   NeedName
	Reason string
}

// Interpreter reads a finished run.
//
// It receives the run's state as Tekton reported it and the parsed artifacts, and returns facts. It
// writes nothing of the host's: what it must remember from one run to the next, a plugin keeps in
// its own storage, keyed by the run's project and name. The host validates what it returns and
// stamps the producer: an interpreter cannot claim to be another plugin.
type Interpreter interface {
	Interpret(ctx context.Context, run RunState, records []parse.Record) ([]facts.Set, error)
}

// RunState is a finished run as Tekton reported it.
type RunState struct {
	// Name is the PipelineRun's, unique on the instance: a run read twice keeps its name.
	Name string
	// ProjectID and ReleaseID are those of the job that launched the run, nil for a run the
	// dashboard observed without launching it.
	ProjectID   *int64
	ReleaseID   *int64
	Status      string
	Reason      string
	StartedAt   *time.Time
	CompletedAt *time.Time
	Tasks       []TaskState
	// Conditions are the queue's at launch. A measure taken alongside other runs is not
	// comparable with a baseline taken alone.
	Conditions Conditions
}

// TaskState is one task of the run. Name is the pipeline's task name, stable across runs.
type TaskState struct {
	Name   string
	Status string
	Reason string
	Steps  []StepState
}

// StepState is one step. ExitCode is nil when the container never terminated.
type StepState struct {
	Name     string
	Status   string
	ExitCode *int32
}

// Conditions are the queue's state when the run started.
type Conditions struct {
	Exclusive         bool
	ConcurrentAtStart int
}

// Step finds a step by task and step name.
func (s RunState) Step(task, step string) (StepState, bool) {
	for _, t := range s.Tasks {
		if t.Name != task {
			continue
		}
		for _, candidate := range t.Steps {
			if candidate.Name == step {
				return candidate, true
			}
		}
	}
	return StepState{}, false
}

// Header names a capability without describing it: what a plugin's descriptor lists.
type Header struct {
	Kind  Kind
	Name  string
	Label string
}
