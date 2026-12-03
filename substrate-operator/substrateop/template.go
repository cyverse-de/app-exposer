package substrateop

import (
	"cmp"
	"maps"
	"slices"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

const (
	appContainerName = "app"
	workVolumeName   = "work"
	// wakeupPath matches vice-operator's readiness check.
	wakeupPath = "/"
	// wakeupTimeoutSeconds is Substrate's default, set so the stored template
	// matches the one built for a retried launch.
	wakeupTimeoutSeconds = 30
)

// grantedResources applies the operator's defaults and limits to a spec's
// asks. Substrate sizes an actor by its limits alone.
func (o *Operator) grantedResources(r opapi.ResourceSpec) opapi.GrantedResources {
	cpu := int64(r.MaxCPUCores * 1000)
	if cpu <= 0 {
		cpu = o.cfg.DefaultResources.CPUMillicores
	}
	mem := cmp.Or(max(r.MaxMemoryBytes, 0), o.cfg.DefaultResources.MemoryBytes)
	return opapi.GrantedResources{
		CPUMillicores: min(cpu, o.cfg.MaxResources.CPUMillicores),
		MemoryBytes:   min(mem, o.cfg.MaxResources.MemoryBytes),
	}
}

// imageRef is the spec's image pinned by its digest. Substrate requires
// pinned images, since changing an image invalidates an actor's snapshots;
// the tag is informational once the digest is set.
func imageRef(spec *opapi.AnalysisSpec) string {
	return spec.Container.Image + "@" + spec.Container.Digest
}

// actorTemplate builds the analysis's template. Each analysis gets its own,
// because templates are immutable and take no per-actor settings.
func (o *Operator) actorTemplate(spec *opapi.AnalysisSpec, r *store.Record) *ateapi.ActorTemplate {
	app := &ateapi.Container{
		Name:  appContainerName,
		Image: imageRef(spec),
		Args:  spec.Container.Arguments,
		Env:   o.env(spec, r),
		WakeupProbe: &ateapi.WakeupProbe{
			HttpGet: &ateapi.HttpGetAction{
				Path: wakeupPath,
				Port: int32(spec.Container.Ports[0]),
			},
			TimeoutSeconds: wakeupTimeoutSeconds,
		},
		// Substrate starts the app in its image's WORKDIR and has no setting
		// to change that; a valid agent spec names that directory, so the
		// durable working directory is where the app starts.
		VolumeMounts: []*ateapi.VolumeMount{{
			Name:      workVolumeName,
			MountPath: spec.Container.WorkingDir,
		}},
	}
	if spec.Container.EntryPoint != "" {
		app.Command = []string{spec.Container.EntryPoint}
	}

	return &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Atespace: r.Atespace, Name: r.Template},
		WorkerSelector: &ateapi.Selector{MatchLabels: o.cfg.WorkerSelector},
		Containers:     []*ateapi.Container{app},
		Volumes:        []*ateapi.Volume{{Name: workVolumeName, DurableDir: &ateapi.DurableDirVolumeSource{}}},
		Resources: &ateapi.ResourceRequirements{Limits: &ateapi.Resources{
			CpuMillicores: r.Resources.CPUMillicores,
			MemoryBytes:   r.Resources.MemoryBytes,
		}},
		SnapshotConfig: &ateapi.SnapshotConfig{
			PreferredFidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
			// A golden snapshot boots the template once at creation, holding a
			// worker, and buys nothing when the template has a single actor.
			GoldenSnapshotConfig: &ateapi.GoldenSnapshotConfig{Mode: ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED},
		},
	}
}

// env is the spec's environment plus the variables vice-operator sets for
// every analysis, sorted so templates are deterministic.
func (o *Operator) env(spec *opapi.AnalysisSpec, r *store.Record) []*ateapi.EnvVar {
	vars := maps.Clone(spec.Environment)
	if vars == nil {
		vars = make(map[string]string, 3)
	}
	vars["REDIRECT_URL"] = o.accessURL(r.Subdomain)
	vars["IPLANT_USER"] = spec.Submitter
	vars["IPLANT_EXECUTION_ID"] = string(spec.ExternalID)

	env := make([]*ateapi.EnvVar, 0, len(vars))
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		env = append(env, &ateapi.EnvVar{Name: k, Value: vars[k]})
	}
	return env
}
