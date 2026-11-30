package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/Cadoles/arkhitekton/internal/blob"
	"github.com/Cadoles/arkhitekton/internal/capabilities"
	"github.com/Cadoles/arkhitekton/internal/catalog"
	"github.com/Cadoles/arkhitekton/internal/config"
	"github.com/Cadoles/arkhitekton/internal/installed"
	"github.com/Cadoles/arkhitekton/internal/live"
	pipelinelib "github.com/Cadoles/arkhitekton/internal/pipelines"
	"github.com/Cadoles/arkhitekton/internal/store"
	"github.com/Cadoles/arkhitekton/internal/tekton"
	"github.com/Cadoles/arkhitekton/internal/ui"
	"github.com/Cadoles/arkhitekton/internal/worker"
	"github.com/Cadoles/arkhitekton/sdk/capability"
	"github.com/Cadoles/arkhitekton/sdk/manifest"
)

// installedPlugins reads the installed plugins from their stored layer. Each layer is read and
// compiled once: it is immutable, named by its digest, and a reload that read every layer again
// would unpack every plugin each time a binding changes.
type installedPlugins struct {
	db      *store.DB
	objects interface {
		Get(ctx context.Context, key string) (io.ReadCloser, error)
	}

	// programs runs the plugins' programs; nil in a role that reads no run.
	programs *programs

	mu       sync.Mutex
	compiled map[string]installed.Plugin
}

// plugin reads one installed plugin, compiled.
func (p *installedPlugins) plugin(ctx context.Context, object string) (installed.Plugin, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if plugin, cached := p.compiled[object]; cached {
		return plugin, nil
	}
	body, err := p.objects.Get(ctx, object)
	if err != nil {
		return installed.Plugin{}, fmt.Errorf("installed plugin %s: %w", object, err)
	}
	defer func() { _ = body.Close() }()
	files, err := installed.Unpack(body, manifest.MaxSize)
	if err != nil {
		return installed.Plugin{}, fmt.Errorf("installed plugin %s: %w", object, err)
	}
	programs := installed.NotRunning
	if p.programs != nil {
		programs = p.programs.runtime()
	}
	plugin, err := installed.Read(files, programs)
	if err != nil {
		return installed.Plugin{}, fmt.Errorf("installed plugin %s: %w", object, err)
	}
	if p.programs != nil {
		p.programs.register(plugin)
	}
	if plugin.Plugin, err = capabilities.Prepare(plugin.Plugin); err != nil {
		return installed.Plugin{}, fmt.Errorf("installed plugin %s: %w", object, err)
	}
	if p.compiled == nil {
		p.compiled = map[string]installed.Plugin{}
	}
	p.compiled[object] = plugin
	return plugin, nil
}

// load reads the installed plugins: the active version of each, and the earlier ones kept to read
// the runs they launched.
func (p *installedPlugins) load(ctx context.Context) (active, earlier []installed.Plugin, err error) {
	rows, err := p.db.InstalledPlugins(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		plugin, err := p.plugin(ctx, row.Object)
		if err != nil {
			return nil, nil, err
		}
		// A version installed before its version table was recorded: recorded now, so that its
		// tables can be purged once it is uninstalled.
		if migrations := plugin.MigrationsTable(); row.MigrationsTable == "" && migrations != "" {
			if err := p.db.NoteMigrationsTable(ctx, row.ID, migrations); err != nil {
				return nil, nil, err
			}
		}
		if row.Active {
			active = append(active, plugin)
		} else {
			earlier = append(earlier, plugin)
		}
	}
	return active, earlier, nil
}

// capabilitySources builds the capabilities in force: the plugins this binary carries and those an
// administrator installed, and the catalogue file completed by the recorded bindings.
type capabilitySources struct {
	cfg       config.Config
	db        *store.DB
	installed *installedPlugins
}

func newCapabilitySources(cfg config.Config, db *store.DB, objects *blob.Client, programs *programs) *capabilitySources {
	return &capabilitySources{cfg: cfg, db: db, installed: &installedPlugins{db: db, objects: objects, programs: programs}}
}

// registry composes the plugins. With a candidate, it is the registry as it would be with the
// candidate active in place of its plugin's active version.
func (s *capabilitySources) registry(ctx context.Context, candidate *capability.Plugin) (*capabilities.Registry, error) {
	installedActive, installedEarlier, err := s.installed.load(ctx)
	if err != nil {
		return nil, err
	}
	var active, earlier []capability.Plugin
	for _, plugin := range installedActive {
		if candidate == nil || plugin.ID != candidate.ID {
			active = append(active, plugin.Plugin)
		}
	}
	if candidate != nil {
		active = append(active, *candidate)
	}
	for _, plugin := range installedEarlier {
		earlier = append(earlier, plugin.Plugin)
	}

	carried := carriedPlugins()
	builtIn := map[string]bool{}
	for _, plugin := range carried {
		builtIn[plugin.ID] = true
	}
	activeVersion := map[string]string{}
	for _, plugin := range active {
		if builtIn[plugin.ID] {
			return nil, fmt.Errorf("plugin %q: the id of a built-in plugin", plugin.ID)
		}
		activeVersion[plugin.ID] = plugin.Version
	}
	registry, err := capabilities.New(append(carried, active...)...)
	if err != nil {
		return nil, err
	}
	var retained []capability.Plugin
	for _, plugin := range earlier {
		if version, carried := activeVersion[plugin.ID]; carried && version != plugin.Version {
			retained = append(retained, plugin)
		}
	}
	if err := registry.Retain(retained...); err != nil {
		return nil, err
	}
	return registry, nil
}

// catalog loads the catalogue file against a registry, completed by bindings.
func (s *capabilitySources) catalog(registry *capabilities.Registry, bindings []catalog.Binding) (*catalog.Catalog, error) {
	return catalog.Load(s.cfg.Tekton.CatalogPath, catalog.WithCapabilities(registry), catalog.WithBindings(bindings))
}

// snapshot builds the capabilities in force, and stops the programs of the versions no longer
// installed.
func (s *capabilitySources) snapshot(ctx context.Context, version int64) (live.Snapshot, error) {
	registry, err := s.registry(ctx, nil)
	if err != nil {
		return live.Snapshot{}, err
	}
	if programs := s.installed.programs; programs != nil {
		active, earlier, err := s.installed.load(ctx)
		if err != nil {
			return live.Snapshot{}, err
		}
		programs.retain(append(active, earlier...))
		programs.activate(active)
	}
	recorded, err := recordedBindings(ctx, s.db)
	if err != nil {
		return live.Snapshot{}, err
	}
	pipelines, err := s.catalog(registry, recorded)
	if err != nil {
		return live.Snapshot{}, err
	}
	return live.Snapshot{Registry: registry, Catalog: pipelines, Version: version}, nil
}

func recordedBindings(ctx context.Context, db *store.DB) ([]catalog.Binding, error) {
	rows, err := db.CapabilityBindings(ctx)
	if err != nil {
		return nil, err
	}
	bindings := make([]catalog.Binding, 0, len(rows))
	for _, row := range rows {
		binding, err := catalog.ParseBinding(row.Binding)
		if err != nil {
			return nil, fmt.Errorf("binding of %s: %w", row.Ref, err)
		}
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

// lenientSnapshot builds the capabilities in force without the recorded bindings that no longer
// hold, and names those it left out.
//
// `config apply` is how an operator replaces such a binding, a capability's workspace removed by a
// new version for instance: it must not be the one tool a broken binding stops. The others are
// kept, with the installed plugins, so that the rest of the files is checked against what runs.
func (s *capabilitySources) lenientSnapshot(ctx context.Context) (live.Snapshot, []error, error) {
	registry, err := s.registry(ctx, nil)
	if err != nil {
		return live.Snapshot{}, nil, err
	}
	recorded, err := recordedBindings(ctx, s.db)
	if err != nil {
		return live.Snapshot{}, nil, err
	}
	var kept []catalog.Binding
	var dropped []error
	for _, binding := range recorded {
		if _, err := s.catalog(registry, append(append([]catalog.Binding{}, kept...), binding)); err != nil {
			dropped = append(dropped, fmt.Errorf("recorded binding of %s left out: %w", binding.Ref, err))
			continue
		}
		kept = append(kept, binding)
	}
	pipelines, err := s.catalog(registry, kept)
	if err != nil {
		return live.Snapshot{}, dropped, err
	}
	return live.Snapshot{Registry: registry, Catalog: pipelines}, dropped, nil
}

// checkBinding builds the catalogue as it would be with one more binding, or a changed one, and says
// why it could not.
func (s *capabilitySources) checkBinding(ctx context.Context, binding catalog.Binding) error {
	registry, err := s.registry(ctx, nil)
	if err != nil {
		return err
	}
	recorded, err := recordedBindings(ctx, s.db)
	if err != nil {
		return err
	}
	next := []catalog.Binding{binding}
	for _, other := range recorded {
		if other.Ref != binding.Ref {
			next = append(next, other)
		}
	}
	_, err = s.catalog(registry, next)
	return err
}

// checkPlugin builds the capabilities as they would be with a plugin active, and says why they could
// not be: checked before installing it and before activating it, so that neither leaves the
// dashboard on capabilities it cannot rebuild.
func (s *capabilitySources) checkPlugin(ctx context.Context, plugin installed.Plugin) error {
	if err := s.checkHooks(ctx, plugin); err != nil {
		return err
	}
	if err := s.checkInterface(ctx, plugin); err != nil {
		return err
	}
	registry, err := s.registry(ctx, &plugin.Plugin)
	if err != nil {
		return err
	}
	recorded, err := recordedBindings(ctx, s.db)
	if err != nil {
		return err
	}
	_, err = s.catalog(registry, recorded)
	return err
}

// checkActivation checks that an installed version can become the active one.
func (s *capabilitySources) checkActivation(ctx context.Context, id int64) error {
	installation, err := s.db.PluginInstallation(ctx, id)
	if err != nil {
		return err
	}
	if installation.State != store.InstallationInstalled {
		return fmt.Errorf("installation %d is %s, not installed", id, installation.State)
	}
	plugin, err := s.installed.plugin(ctx, installation.Object)
	if err != nil {
		return err
	}
	return s.checkPlugin(ctx, plugin)
}

// carried lists the plugins whose Tekton definitions stay: the built-in ones and those installed.
func (s *capabilitySources) carried(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.InstalledPlugins(ctx)
	if err != nil {
		return nil, err
	}
	carried := map[string]bool{}
	for _, plugin := range carriedPlugins() {
		carried[plugin.ID] = true
	}
	for _, row := range rows {
		carried[row.PluginID] = true
	}
	return carried, nil
}

// startingCapabilities builds the first snapshot. A recorded binding or an installed plugin that no
// longer holds must not keep the dashboard from starting: it starts on the built-in plugins and the
// catalogue file alone, says so, and the reloader keeps trying.
func startingCapabilities(ctx context.Context, sources *capabilitySources, logger *slog.Logger) (*live.Holder, *live.Reloader, error) {
	version, err := sources.db.CapabilityVersion(ctx)
	if err != nil {
		return nil, nil, err
	}
	first, err := sources.snapshot(ctx, version)
	if err != nil {
		logger.Error("recorded bindings and installed plugins not applied, starting on the built-in plugins and the catalogue file", "error", err)
		registry, regErr := carriedRegistry()
		if regErr != nil {
			return nil, nil, regErr
		}
		pipelines, fileErr := sources.catalog(registry, nil)
		if fileErr != nil {
			return nil, nil, fileErr
		}
		// Built from no version of the counter: the reloader builds again at its first pass.
		first = live.Snapshot{Registry: registry, Catalog: pipelines, Version: -1}
	}
	holder := live.NewHolder(first)
	return holder, live.NewReloader(holder, sources.db.CapabilityVersion, sources.snapshot, capabilityReloadInterval, logger), nil
}

// AcceptedSources is what the puller reads from the database: the plugin ids an administrator
// accepted despite an unrecognised source.
type AcceptedSources interface {
	AcceptedSources(ctx context.Context) ([]string, error)
}

// pluginPuller pulls a plugin as the operator configured: the keys it trusts, read at each
// installation so that a key added or withdrawn applies without a restart, and how registries are
// reached.
//
// The accepted sources are read at each installation for the same reason: an acceptance
// withdrawn applies to the next installation, without a restart.
func pluginPuller(cfg config.Config, accepted AcceptedSources) func(ctx context.Context, reference string) (installed.Pulled, error) {
	return func(ctx context.Context, reference string) (installed.Pulled, error) {
		trusted, err := trustedKeys(cfg.Plugins)
		if err != nil {
			return installed.Pulled{}, err
		}
		letIn := cfg.Plugins.AllowUnsigned
		if accepted != nil {
			recorded, err := accepted.AcceptedSources(ctx)
			if err != nil {
				return installed.Pulled{}, err
			}
			// The operator's list and the administrator's acceptances answer the same question,
			// and nothing distinguishes them once the plugin is pulled: both say this id may
			// install from a source the instance cannot vouch for.
			letIn = append(append([]string{}, letIn...), recorded...)
		}
		return installed.Pull(ctx, pluginRegistries(cfg), trusted, letIn, cfg.Plugins.OfferUnrecognised, reference)
	}
}

// pluginRegistries says how the plugins' registries are reached, for pulling and for checking.
func pluginRegistries(cfg config.Config) installed.Registries {
	registries := installed.Registries{PlainHTTP: cfg.Plugins.PlainHTTP}
	// Optional: with no credentials mounted, registries are reached anonymously.
	if _, err := os.Stat(cfg.Plugins.RegistryAuth); cfg.Plugins.RegistryAuth != "" && err == nil {
		registries.DockerConfig = cfg.Plugins.RegistryAuth
	}
	return registries
}

// pluginResolver resolves the installations asked for by repository or by tag.
func pluginResolver(cfg config.Config) func(ctx context.Context, raw string) (installed.Source, string, error) {
	return func(ctx context.Context, raw string) (installed.Source, string, error) {
		return installed.ResolveSource(ctx, pluginRegistries(cfg), raw)
	}
}

// pluginReleases finds the newer versions the plugins' repositories publish.
func pluginReleases(cfg config.Config) worker.LatestRelease {
	return func(ctx context.Context, repository, current string) (installed.Release, bool, error) {
		return installed.Latest(ctx, pluginRegistries(cfg), repository, current)
	}
}

// trustedKeys reads the keys a plugin must be signed with.
//
// None is an error unless something else can let a plugin in: the operator's unsigned list, or an
// administrator's acceptance. Otherwise no installation could ever succeed, and saying so at the
// first attempt is better than pulling an artifact to refuse it.
func trustedKeys(plugins config.PluginsConfig) ([]installed.TrustedKey, error) {
	if plugins.TrustedKeys == "" {
		if len(plugins.AllowUnsigned) > 0 || plugins.OfferUnrecognised {
			return nil, nil
		}
		return nil, errors.New("no key trusted to sign plugins: PLUGIN_TRUSTED_KEYS names no file")
	}
	raw, err := os.ReadFile(plugins.TrustedKeys)
	if errors.Is(err, fs.ErrNotExist) {
		if len(plugins.AllowUnsigned) > 0 || plugins.OfferUnrecognised {
			return nil, nil
		}
		return nil, fmt.Errorf("no key trusted to sign plugins: %s is not mounted", plugins.TrustedKeys)
	}
	if err != nil {
		return nil, fmt.Errorf("trusted keys: %w", err)
	}
	return installed.ParseTrustedKeys(raw)
}

// capabilityReloadInterval bounds how long an installation or a binding takes to apply.
const capabilityReloadInterval = 30 * time.Second

// capabilityReconciler wires the installation and the check of the bound capabilities.
func capabilityReconciler(
	cluster *tekton.Client, cfg config.Config, inForce *live.Holder, sources *capabilitySources,
	sink worker.AvailabilitySink, logger *slog.Logger,
) *worker.CapabilityReconciler {
	var installer worker.ResourceInstaller
	if built, err := libraryInstaller(cluster, cfg); err != nil {
		logger.Warn("pipeline installation unavailable", "reason", err,
			"consequence", "the pipelines already present are used, and checked")
	} else {
		installer = built
	}
	resources := func() []pipelinelib.Resource {
		snapshot := inForce.Current()
		bound, err := boundResources(snapshot.Catalog, snapshot.Registry)
		if err != nil {
			logger.Error("bound capabilities' definitions", "error", err)
		}
		return bound
	}
	declared := func() worker.Declarations { return declaredDefinitions(inForce.Current().Registry) }
	return worker.NewCapabilityReconciler(installer, resources, inForce.Catalogs(), cluster, sink, logger).
		WithPruning(sources.carried, declared)
}

// declaredDefinitions are the definitions each plugin of the registry ships, bound or not: a
// capability unbound keeps its definitions, only a version that dropped one withdraws it.
func declaredDefinitions(registry *capabilities.Registry) worker.Declarations {
	declared := worker.Declarations{}
	for _, plugin := range registry.Plugins() {
		ships := map[string]bool{}
		for _, pipeline := range plugin.Pipelines {
			for _, manifest := range pipeline.Spec.Manifests {
				ships[manifest.Kind+"/"+manifest.Name] = true
			}
		}
		declared[plugin.ID] = ships
	}
	return declared
}

// boundResources are the definitions the bound capabilities ship, each once.
func boundResources(pipelines *catalog.Catalog, registry *capabilities.Registry) ([]pipelinelib.Resource, error) {
	seen := map[string]bool{}
	var resources []pipelinelib.Resource
	for _, pipeline := range pipelines.Pipelines {
		if pipeline.Capability == "" {
			continue
		}
		ref, err := capability.ParseRef(pipeline.Capability)
		if err != nil {
			return nil, err
		}
		declared, _, _ := registry.Pipeline(ref)
		for _, manifest := range declared.Spec.Manifests {
			key := manifest.Kind + "/" + manifest.Name
			if seen[key] {
				continue
			}
			seen[key] = true
			resources = append(resources, pipelinelib.Resource{
				Name: manifest.Name, Kind: manifest.Kind, Manifest: manifest.YAML, Plugin: ref.Plugin,
			})
		}
	}
	return resources, nil
}

// pluginVersions gives, by plugin, the version a registry carries.
func pluginVersions(registry *capabilities.Registry) map[string]string {
	versions := map[string]string{}
	for _, plugin := range registry.Plugins() {
		versions[plugin.ID] = plugin.Version
	}
	return versions
}

// pluginVersionIn reads a plugin's version from the registry in force at the moment of asking.
func pluginVersionIn(registries capabilities.Source) func(plugin string) string {
	return func(plugin string) string {
		found, err := capabilities.Of(registries).Plugin(plugin)
		if err != nil {
			return ""
		}
		return found.Version
	}
}

// checkInterface refuses a plugin whose screens, menu entries and blocks would not compose with
// the core's and the active plugins': refused now, not left out of every screen later.
func (s *capabilitySources) checkInterface(ctx context.Context, plugin installed.Plugin) error {
	if plugin.Native == nil {
		return nil
	}
	// A script alone registered a whole module under the contract arkhitekton 0.4 retired: its
	// components now show only where resources name them.
	if declared := plugin.Native.Manifest.UI; declared != nil && declared.Entry != "" && len(declared.Resources) == 0 {
		return errors.New("its interface is a script without resources (ui.resources): the module contract it registers was retired, its screens would not show")
	}
	if len(plugin.Native.Interface) == 0 {
		return nil
	}
	active, _, err := s.installed.load(ctx)
	if err != nil {
		return err
	}
	byID := map[string]installed.Plugin{}
	for _, other := range active {
		byID[other.ID] = other
	}
	if err := ui.Check(ui.Core(), contributions(byID), contributionOf(plugin), interfaceOptions); err != nil {
		return fmt.Errorf("its interface: %w", err)
	}
	return nil
}

// checkHooks refuses a plugin that would state the facts of a promotion beside another: the same
// promotion would be stated twice, under two names.
func (s *capabilitySources) checkHooks(ctx context.Context, plugin installed.Plugin) error {
	if plugin.Native == nil || !slices.Contains(plugin.Native.Manifest.Hooks, manifest.HookPromotionFacts) {
		return nil
	}
	active, _, err := s.installed.load(ctx)
	if err != nil {
		return err
	}
	for _, other := range active {
		if other.ID != plugin.ID && other.Native != nil && slices.Contains(other.Native.Manifest.Hooks, manifest.HookPromotionFacts) {
			return fmt.Errorf("plugin %q already states the facts of a promotion; two would state each one twice", other.ID)
		}
	}
	return nil
}
