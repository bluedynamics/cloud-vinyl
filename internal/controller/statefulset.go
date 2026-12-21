/*
Copyright 2026.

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

package controller

import (
	"context"
	"fmt"
	"maps"
	"os"
	"sort"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	vinylv1 "github.com/bluedynamics/cloud-vinyl/api/v1"
	"github.com/bluedynamics/cloud-vinyl/internal/agent"
	"github.com/bluedynamics/cloud-vinyl/internal/catalog"
)

// labelVinylCacheName is the label key used to identify resources belonging to a VinylCache.
const labelVinylCacheName = "vinyl.bluedynamics.eu/cache-name"

const (
	// labelApp is the label key carrying the VinylCache name. The StatefulSet
	// selector, the Services and the NetworkPolicies all select on it, so they
	// have to agree.
	labelApp = "app"
	// portNameCacheHTTP names the Varnish HTTP port on both the container and
	// the Services that target it.
	portNameCacheHTTP = "cache-http"
	// varnishSecretPath is where the -S shared secret is mounted. It is passed
	// to varnishd as an argument and to the agent via VARNISH_SECRET_FILE.
	varnishSecretPath = "/etc/varnish/secret" //nolint:gosec // Mount path, not a credential
	// volumeVarnishWorkdir is the emptyDir backing varnishWorkdirMountPath.
	volumeVarnishWorkdir = "varnish-workdir"
	// varnishWorkdirMountPath is where the varnish-workdir volume is mounted:
	// on the varnish container itself (read-write, for the VSM/VSL) and on
	// the exporter and tracer sidecars (read-only).
	varnishWorkdirMountPath = "/var/lib/varnish"
	// varnishWorkdir is varnishd's instance directory (-n). It is passed to
	// varnishd and to both sidecars explicitly instead of relying on the
	// compiled-in default, which differs between builds (Vinyl Cache uses
	// /var/lib/vinyl-cache/vinyld).
	varnishWorkdir = varnishWorkdirMountPath + "/varnishd"
	// bootstrapVCLPath is where the bootstrap VCL ConfigMap is mounted and
	// what varnishd loads with -f at startup.
	bootstrapVCLPath = "/etc/varnish/default.vcl"
	// varnishAdminAddr is the -T admin CLI listener the agent connects to.
	varnishAdminAddr = "127.0.0.1:6082"
	// agentContainerName is the vinyl-agent sidecar's container name.
	agentContainerName = "vinyl-agent"
	// defaultProxyProtocolPort is the PROXY listener's port when
	// spec.proxyProtocol is enabled without a port.
	defaultProxyProtocolPort = int32(8081)
)

const (
	// exporterPort is the default prometheus_varnish_exporter listen port.
	exporterPort = int32(9131)
)

const (
	// tracerMetricsPort is the tracer sidecar's Prometheus /metrics port.
	tracerMetricsPort = int32(9464)
)

const (
	// varnishPreStopSleepSeconds is how long the varnish container sleeps in its
	// preStop hook, giving endpoint removal time to propagate before varnishd is
	// signalled so in-flight requests are not cut off.
	varnishPreStopSleepSeconds = 5

	// varnishTerminationGracePeriodSeconds bounds pod shutdown. It must stay above
	// varnishPreStopSleepSeconds and below the Kubernetes default of 30s.
	//
	// The upper bound matters beyond shutdown speed: the namespace controller uses
	// the *declared* grace period, not the observed one, to estimate how long to
	// wait before re-sweeping a terminating namespace, and requeues after
	// estimate/2+1 seconds. Leaving this at the 30s default produced a 16s requeue
	// quantum and made namespace teardown land at ~42s, overshooting the 30s
	// Chainsaw cleanup timeout in E2E (see issue #63).
	varnishTerminationGracePeriodSeconds = 15
)

// reconcileStatefulSet creates or updates the StatefulSet for the VinylCache.
// rt is the effective runtime (catalog entry with the spec overrides applied,
// see effectiveRuntime).
func (r *VinylCacheReconciler) reconcileStatefulSet(ctx context.Context, vc *vinylv1.VinylCache, rt catalog.Runtime) error {
	traits := traitsFor(rt.Flavor)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vc.Name,
			Namespace: vc.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sts, func() error {
		if err := ctrl.SetControllerReference(vc, sts, r.Scheme); err != nil {
			return err
		}
		// Before 1.1 the StatefulSet itself carried no labels, only its
		// pod template. The label lets a later release scope the
		// StatefulSet informer like the other owned types (see
		// CacheOptions); until every StatefulSet has been reconciled once
		// with it, that would hide the existing ones.
		if sts.Labels == nil {
			sts.Labels = map[string]string{}
		}
		sts.Labels[labelVinylCacheName] = vc.Name

		parallel := appsv1.ParallelPodManagement
		replicas := vc.Spec.Replicas

		podLabels := map[string]string{
			labelApp:            vc.Name,
			labelVinylCacheName: vc.Name,
		}
		// Merge user-defined pod labels.
		maps.Copy(podLabels, vc.Spec.Pod.Labels)

		// Build Varnish container. The operator runs varnishd itself rather
		// than the image entrypoint; see varnishdArgs.
		varnishContainer := corev1.Container{
			Name:    "varnish",
			Image:   rt.Daemon,
			Command: []string{traits.daemonCommand},
			Args:    varnishdArgs(vc),
			Env:     varnishEnv(vc),
			Ports: []corev1.ContainerPort{
				{Name: portNameCacheHTTP, ContainerPort: varnishPort, Protocol: corev1.ProtocolTCP},
			},
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      agentTokenKey,
					MountPath: "/run/vinyl",
					ReadOnly:  true,
				},
				{
					Name:      varnishSecretKey,
					MountPath: varnishSecretPath,
					SubPath:   varnishSecretKey,
					ReadOnly:  true,
				},
				{
					Name:      volumeVarnishWorkdir,
					MountPath: varnishWorkdirMountPath,
				},
				{
					Name:      "varnish-tmp",
					MountPath: "/tmp",
				},
				{
					Name:      "bootstrap-vcl",
					MountPath: bootstrapVCLPath,
					SubPath:   "default.vcl",
					ReadOnly:  true,
				},
			},
			Lifecycle: &corev1.Lifecycle{
				PreStop: &corev1.LifecycleHandler{
					Exec: &corev1.ExecAction{
						Command: []string{"sleep", strconv.Itoa(varnishPreStopSleepSeconds)},
					},
				},
			},
			SecurityContext: &corev1.SecurityContext{
				RunAsNonRoot:             new(true),
				ReadOnlyRootFilesystem:   new(true),
				AllowPrivilegeEscalation: new(false),
			},
			Resources: varnishResources(vc),
		}
		fileStorages := provisionedFileStorages(vc.Spec.Storage)
		varnishContainer.VolumeMounts = append(varnishContainer.VolumeMounts, fileStorageMounts(fileStorages)...)

		// Append user-declared volume mounts to the varnish container.
		if len(vc.Spec.Pod.VolumeMounts) > 0 {
			varnishContainer.VolumeMounts = append(varnishContainer.VolumeMounts, vc.Spec.Pod.VolumeMounts...)
		}

		// Add proxy protocol port if enabled.
		if vc.Spec.ProxyProtocol.Enabled {
			varnishContainer.Ports = append(varnishContainer.Ports, corev1.ContainerPort{
				Name:          "proxy",
				ContainerPort: proxyProtocolPort(vc),
				Protocol:      corev1.ProtocolTCP,
			})
		}

		// Build agent sidecar container.
		// Agent image: use AGENT_IMAGE env var (set by Helm chart from operator image),
		// falling back to the varnish image for backward compatibility.
		agentImage := os.Getenv("AGENT_IMAGE")
		if agentImage == "" {
			agentImage = rt.Daemon
		}
		agentContainer := corev1.Container{
			Name:      agentContainerName,
			Image:     agentImage,
			Resources: sidecarResources(vc.Spec.Agent.Resources, defaultAgentResources),
			Ports: []corev1.ContainerPort{
				{Name: "agent", ContainerPort: agentPort, Protocol: corev1.ProtocolTCP},
			},
			Env: []corev1.EnvVar{
				{Name: "VARNISH_SECRET_FILE", Value: varnishSecretPath},
				{Name: "AGENT_TOKEN_FILE", Value: "/run/vinyl/agent-token"},
			},
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      agentTokenKey,
					MountPath: "/run/vinyl",
					ReadOnly:  true,
				},
				{
					Name:      varnishSecretKey,
					MountPath: varnishSecretPath,
					SubPath:   varnishSecretKey,
					ReadOnly:  true,
				},
			},
			// started flips only once the agent listens; collectPeers waits
			// for it before pushing VCL (#136). Up to a minute to start.
			StartupProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path: "/livez",
						Port: intstr.FromInt32(agentPort),
					},
				},
				PeriodSeconds:    1,
				FailureThreshold: 60,
			},
			// /health waits up to agent.HealthTimeout for varnishd's admin
			// CLI, which stalls while a pushed VCL compiles. The probe waits
			// as long: with the 1s default, a push of a large VCL could fail
			// the readiness of every cache pod at once.
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path: "/health",
						Port: intstr.FromInt32(agentPort),
					},
				},
				InitialDelaySeconds: 5,
				PeriodSeconds:       5,
				TimeoutSeconds:      int32(agent.HealthTimeout / time.Second),
				FailureThreshold:    6,
			},
			SecurityContext: &corev1.SecurityContext{
				RunAsNonRoot:             new(true),
				ReadOnlyRootFilesystem:   new(true),
				AllowPrivilegeEscalation: new(false),
			},
		}

		volumes := []corev1.Volume{
			{
				Name: agentTokenKey,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: agentSecretName,
						Items: []corev1.KeyToPath{
							{Key: agentTokenKey, Path: agentTokenKey},
						},
					},
				},
			},
			{
				Name: varnishSecretKey,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: agentSecretName,
						Items: []corev1.KeyToPath{
							{Key: varnishSecretKey, Path: varnishSecretKey},
						},
					},
				},
			},
			{
				Name:         volumeVarnishWorkdir,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			},
			{
				Name:         "varnish-tmp",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			},
			{
				Name: "bootstrap-vcl",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: vc.Name + "-bootstrap-vcl",
						},
					},
				},
			},
		}

		volumes = append(volumes, fileStorageVolumes(fileStorages)...)

		// Append user-declared pod volumes after the operator-managed defaults.
		if len(vc.Spec.Pod.Volumes) > 0 {
			volumes = append(volumes, vc.Spec.Pod.Volumes...)
		}

		containers := []corev1.Container{varnishContainer, agentContainer}
		if exp := vc.Spec.Monitoring.Exporter; exp != nil && exp.Enabled {
			containers = append(containers, buildExporterContainer(exp, rt.Exporter, traits))
		}
		if vc.Spec.Tracing.Enabled {
			containers = append(containers, buildTracerContainer(vc, rt.Tracer, traits))
		}

		uid := int64(65532)
		grace := int64(varnishTerminationGracePeriodSeconds)
		podSpec := corev1.PodSpec{
			Containers:                    containers,
			Volumes:                       volumes,
			NodeSelector:                  vc.Spec.Pod.NodeSelector,
			Tolerations:                   vc.Spec.Pod.Tolerations,
			Affinity:                      podAffinity(vc, r.PodAntiAffinity),
			PriorityClassName:             vc.Spec.Pod.PriorityClass,
			TerminationGracePeriodSeconds: &grace,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:  &uid,
				RunAsGroup: &uid,
				FSGroup:    &uid,
			},
		}

		sts.Spec = appsv1.StatefulSetSpec{
			Replicas:            &replicas,
			PodManagementPolicy: parallel,
			Selector: &metav1.LabelSelector{
				MatchLabels: podSelectorLabels(vc),
			},
			ServiceName: vc.Name,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: vc.Spec.Pod.Annotations,
				},
				Spec: podSpec,
			},
			VolumeClaimTemplates: vc.Spec.VolumeClaimTemplates,
		}

		return nil
	})

	if err != nil {
		return fmt.Errorf("reconciling StatefulSet: %w", err)
	}
	return nil
}

// buildExporterContainer returns the prometheus_varnish_exporter sidecar. It
// shares the varnish-workdir volume read-only to read the VSM (varnishstat) data.
// Default resources of the sidecars, used when the spec sets neither requests
// nor limits (#205). A namespace with a ResourceQuota on CPU or memory rejects
// a pod with a container that lacks them. Measured in production (2026-11):
// the agent peaks at about 9Mi and the exporter at about 21Mi, both near 1m
// CPU. The tracer gets no default: its load follows the traffic.
var (
	defaultAgentResources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
	}
	defaultExporterResources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
	}
)

// sidecarResources returns the resources set in the spec, or the default when
// the spec sets nothing. A partly set block is used as is: whoever sets
// resources decides all of them.
func sidecarResources(set, def corev1.ResourceRequirements) corev1.ResourceRequirements {
	if len(set.Requests) > 0 || len(set.Limits) > 0 || len(set.Claims) > 0 {
		return *set.DeepCopy()
	}
	return *def.DeepCopy()
}

func buildExporterContainer(exp *vinylv1.ExporterSpec, image string, t flavorTraits) corev1.Container {
	port := exporterPort
	if exp.Port != 0 {
		port = exp.Port
	}
	args := []string{"-n", varnishWorkdir, "-web.listen-address", fmt.Sprintf(":%d", port)}
	if t.varnishstatPath != "" {
		args = append(args, "-varnishstat-path", t.varnishstatPath)
	}
	return corev1.Container{
		Name:  "vinyl-exporter",
		Image: image,
		// -n is handed to varnishstat; see varnishWorkdir. The listen
		// address follows spec.monitoring.exporter.port, which the
		// containerPort and the exporter NetworkPolicy already use.
		Args: args,
		Ports: []corev1.ContainerPort{
			{Name: "exporter", ContainerPort: port, Protocol: corev1.ProtocolTCP},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeVarnishWorkdir, MountPath: varnishWorkdirMountPath, ReadOnly: true},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             new(true),
			ReadOnlyRootFilesystem:   new(true),
			AllowPrivilegeEscalation: new(false),
		},
		Resources: sidecarResources(exp.Resources, defaultExporterResources),
	}
}

// buildTracerContainer returns the vinyl-tracer sidecar. It shares the
// varnish-workdir volume read-only to read the VSL, and exports OTLP spans
// to the endpoint from spec.tracing.
func buildTracerContainer(vc *vinylv1.VinylCache, image string, t flavorTraits) corev1.Container {
	tr := vc.Spec.Tracing
	protocol := tr.OTLP.Protocol
	if protocol == "" {
		protocol = "grpc"
	}
	service := tr.ServiceName
	if service == "" {
		service = vc.Name
	}
	return corev1.Container{
		Name:  "vinyl-tracer",
		Image: image,
		Env: []corev1.EnvVar{
			{Name: "OTLP_ENDPOINT", Value: tr.OTLP.Endpoint},
			{Name: "OTLP_PROTOCOL", Value: protocol},
			{Name: "OTLP_INSECURE", Value: strconv.FormatBool(tr.OTLP.Insecure)},
			{Name: "TRACER_SERVICE_NAME", Value: service},
			{Name: "VARNISH_WORKDIR", Value: varnishWorkdir},
			{Name: "VARNISHLOG_PATH", Value: t.varnishlogPath},
		},
		Ports: []corev1.ContainerPort{
			{Name: "tracer-metrics", ContainerPort: tracerMetricsPort, Protocol: corev1.ProtocolTCP},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeVarnishWorkdir, MountPath: varnishWorkdirMountPath, ReadOnly: true},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             new(true),
			ReadOnlyRootFilesystem:   new(true),
			AllowPrivilegeEscalation: new(false),
		},
		Resources: tr.Resources,
	}
}

// varnishdArgs returns varnishd's full argument list. The operator sets the
// container command to varnishd instead of running the image entrypoint,
// because the docker-library entrypoint added arguments the operator did not
// control:
//   - its own -s malloc,$VARNISH_SIZE, a hidden 100 MB storage s0 that took
//     most allocations next to spec.storage (#113) and collided with a
//     storage named s0 (#44);
//   - its listeners, independent of spec.proxyProtocol.
//
// Other images have no such entrypoint at all. The image only needs varnishd
// on its PATH.
//
// Without spec.storage, no -s is passed and varnishd creates its default
// storage s0 (malloc, 100 MB), the same size the entrypoint used.
func varnishdArgs(vc *vinylv1.VinylCache) []string {
	args := []string{
		"-F",
		"-f", bootstrapVCLPath,
		"-n", varnishWorkdir,
		"-a", fmt.Sprintf("http=:%d,HTTP", varnishPort),
	}
	if vc.Spec.ProxyProtocol.Enabled {
		args = append(args, "-a", fmt.Sprintf("proxy=:%d,PROXY", proxyProtocolPort(vc)))
	}
	args = append(args,
		// The pods run as UID 65532; the default jail needs root.
		"-j", "none",
		// Admin CLI and shared secret for the agent sidecar.
		"-T", varnishAdminAddr,
		"-S", varnishSecretPath,
		// The entrypoint enabled HTTP/2, so caches keep it. -p feature
		// values accumulate and spec.varnishParameters comes later, so
		// {feature: "-http2"} there turns it off again.
		"-p", "feature=+http2",
	)
	args = append(args, storageArgs(vc.Spec.Storage)...)
	args = append(args, varnishParamArgs(vc.Spec.VarnishParams)...)
	return args
}

// proxyProtocolPort is the PROXY listener's port: spec.proxyProtocol.port,
// or defaultProxyProtocolPort when unset.
func proxyProtocolPort(vc *vinylv1.VinylCache) int32 {
	if vc.Spec.ProxyProtocol.Port != 0 {
		return vc.Spec.ProxyProtocol.Port
	}
	return defaultProxyProtocolPort
}

// storageArgs renders spec.storage entries as varnishd "-s <name>=<type>,..."
// command-line args. See https://varnish-cache.org/docs/8.0/reference/varnishd.html#argument-list
// for the syntax accepted by -s.
func storageArgs(storage []vinylv1.StorageSpec) []string {
	if len(storage) == 0 {
		return nil
	}
	args := make([]string, 0, 2*len(storage))
	for _, s := range storage {
		var spec string
		switch s.Type {
		case "malloc":
			// -s <name>=malloc,<size>
			spec = fmt.Sprintf("%s=malloc,%d", s.Name, s.Size.Value())
		case "file":
			// -s <name>=file,<path>,<size>; without a path the operator
			// provisions the volume (#131).
			spec = fmt.Sprintf("%s=file,%s,%d", s.Name, fileStoragePath(s), s.Size.Value())
		default:
			continue // webhook already rejects other types; belt-and-braces skip
		}
		args = append(args, "-s", spec)
	}
	return args
}

const (
	// envMallocConf is read by jemalloc, which varnishd links in the stock
	// image. Other allocators ignore it.
	envMallocConf = "MALLOC_CONF"
	// jemallocBaseConf keeps varnishd's malloc storage heap close to the
	// storage size under eviction churn (issue #114). With jemalloc's
	// defaults the heap fragmented to more than twice the storage size:
	//   - thp:never stops transparent huge pages from backing sparsely used
	//     extents with 2 MiB pages; it uses MADV_NOHUGEPAGE, so it also
	//     holds when the host has THP "always".
	//   - background_thread:true purges unused pages asynchronously instead
	//     of only when an arena happens to see allocation activity.
	//   - dirty_decay_ms:5000 and muzzy_decay_ms:0 return freed pages to the
	//     kernel after 5s (default 10s) and skip the lazily-reclaimed muzzy
	//     state, so freed memory leaves RSS instead of lingering.
	jemallocBaseConf = "thp:never,background_thread:true,dirty_decay_ms:5000,muzzy_decay_ms:0"
	// jemallocArenasPerCPU mirrors jemalloc's own default of 4 arenas per CPU.
	jemallocArenasPerCPU = 4
)

// defaultMallocConf returns the operator's MALLOC_CONF for the varnish
// container. jemalloc sizes its arena count from the CPUs it can see, which in
// a container are the node's, not the cgroup limit: a pod limited to 0.5 CPU on
// a 20-core node got 80 arenas, each holding its own free memory. With a CPU
// limit, narenas is derived from the limit instead (rounded up to whole CPUs).
// Without one, the pod can really use the node's CPUs, so jemalloc's default
// stands.
func defaultMallocConf(res corev1.ResourceRequirements) string {
	cpu, ok := res.Limits[corev1.ResourceCPU]
	if !ok || cpu.Sign() <= 0 {
		return jemallocBaseConf
	}
	cpus := (cpu.MilliValue() + 999) / 1000
	return fmt.Sprintf("%s,narenas:%d", jemallocBaseConf, jemallocArenasPerCPU*cpus)
}

// varnishEnv builds the varnish container's environment: the operator defaults
// followed by spec.pod.env. A user entry named like a default replaces it in
// place, which keeps the order stable across reconciles.
func varnishEnv(vc *vinylv1.VinylCache) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: envMallocConf, Value: defaultMallocConf(vc.Spec.Resources)},
	}
	defaults := len(env)
	for _, e := range vc.Spec.Pod.Env {
		replaced := false
		for i := range defaults {
			if env[i].Name == e.Name {
				env[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			env = append(env, e)
		}
	}
	return env
}

// varnishParamArgs turns spec.varnishParameters into "-p key=value" args for
// varnishd, one pair per entry, sorted by key.
//
// The sort is load-bearing, not cosmetic: Go map iteration order is
// randomized per process, so building the args slice by ranging over the map
// directly would make the pod template's Args order differ between one
// reconcile and the next even though the params themselves didn't change.
// controllerutil.CreateOrUpdate diffs the built object against the stored
// one, so a reordered-but-otherwise-identical Args slice reads as a change
// and the StatefulSet would be updated, and its pods rolled, on every single
// reconcile.
func varnishParamArgs(params map[string]string) []string {
	if len(params) == 0 {
		return nil
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	args := make([]string, 0, 2*len(params))
	for _, k := range keys {
		args = append(args, "-p", fmt.Sprintf("%s=%s", k, params[k]))
	}
	return args
}
