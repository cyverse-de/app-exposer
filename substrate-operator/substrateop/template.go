package substrateop

import (
	"cmp"
	"maps"
	"path"
	"slices"
	"strconv"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

const (
	appContainerName       = "app"
	transfersContainerName = "transfers"
	workVolumeName         = "work"
	trustVolumeName        = "egress-trust"
	// trustDir holds the CAs the transfers container trusts: the egress
	// gateway's, which signs its intercepted broker connection, and public ones.
	trustDir  = "/run/ate/egress-trust-bundle"
	trustFile = "trust-bundle.pem"
	// defaultWorkingDir holds the durable working directory when neither the
	// app nor its image names one. The app then starts in "/", outside it.
	defaultWorkingDir = "/de-app-work"
	// wakeupPath matches vice-operator's readiness check.
	wakeupPath = "/"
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

// imageRef is the spec's image as a reference, before pinning.
func imageRef(spec *opapi.AnalysisSpec) string {
	if spec.Container.Tag == "" {
		return spec.Container.Image
	}
	return spec.Container.Image + ":" + spec.Container.Tag
}

// workingDir is where the analysis's durable working directory is mounted.
// Substrate containers have no working-dir setting and start in the image's
// WORKDIR, so an app whose spec names a different directory starts outside
// its durable one.
func workingDir(spec *opapi.AnalysisSpec, image images.Image) string {
	dir := cmp.Or(spec.Container.WorkingDir, image.WorkingDir, defaultWorkingDir)
	if dir != cmp.Or(image.WorkingDir, "/") {
		log.Warnf("analysis %s starts in %q, outside its working directory %q, because Substrate always starts an app in its image's WORKDIR", spec.AnalysisID, cmp.Or(image.WorkingDir, "/"), dir)
	}
	return dir
}

// actorTemplate builds the analysis's template from a resolved image. Each
// analysis gets its own, because templates are immutable and take no
// per-actor settings.
func (o *Operator) actorTemplate(spec *opapi.AnalysisSpec, r *store.Record, image images.Image) *ateapi.ActorTemplate {
	dir := workingDir(spec, image)
	app := &ateapi.Container{
		Name:  appContainerName,
		Image: image.Ref,
		Args:  spec.Container.Arguments,
		Env:   o.env(spec, r),
		WakeupProbe: &ateapi.WakeupProbe{HttpGet: &ateapi.HttpGetAction{
			Path: wakeupPath,
			Port: int32(spec.Container.Ports[0]),
		}},
		VolumeMounts: []*ateapi.VolumeMount{{
			Name:      workVolumeName,
			MountPath: dir,
		}},
	}
	if spec.Container.EntryPoint != "" {
		app.Command = []string{spec.Container.EntryPoint}
	}

	containers := []*ateapi.Container{app}
	volumes := []*ateapi.Volume{{Name: workVolumeName, DurableDir: &ateapi.DurableDirVolumeSource{}}}
	if t := o.cfg.Transfers; t != nil {
		containers = append(containers, transfersContainer(t, dir, spec.Container.UID))
		volumes = append(volumes, &ateapi.Volume{Name: trustVolumeName, SystemInfo: &ateapi.SystemInfoVolumeSource{
			DataSources: []*ateapi.SystemInfoDataSource{{TrustBundle: &ateapi.TrustBundleDataSource{
				Names: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
				Path:  trustFile,
			}}},
		}})
	}

	return &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Atespace: r.Atespace, Name: r.Template},
		WorkerSelector: &ateapi.Selector{MatchLabels: o.cfg.WorkerSelector},
		Containers:     containers,
		Volumes:        volumes,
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

// transfersContainer runs vice-transfers on the app's working directory. It
// stages the inputs as it starts, alongside the app, and gives them to the
// app's user.
func transfersContainer(t *TransfersConfig, dir string, uid int) *ateapi.Container {
	return &ateapi.Container{
		Name:  transfersContainerName,
		Image: t.Image,
		Args:  []string{"--broker-url", t.BrokerURL.String(), "--dir", dir, "--uid", strconv.Itoa(uid)},
		Env:   []*ateapi.EnvVar{{Name: "SSL_CERT_FILE", Value: path.Join(trustDir, trustFile)}},
		// Substrate's default set lacks both: CHOWN gives downloads to the
		// app's user, and DAC_OVERRIDE writes into its folders and reads its
		// files for upload, whatever their modes.
		SecurityContext: &ateapi.SecurityContext{Capabilities: &ateapi.Capabilities{Add: []string{"CHOWN", "DAC_OVERRIDE"}}},
		VolumeMounts: []*ateapi.VolumeMount{
			{Name: workVolumeName, MountPath: dir},
			{Name: trustVolumeName, MountPath: trustDir},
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
