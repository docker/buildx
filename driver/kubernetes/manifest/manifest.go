package manifest

import (
	"fmt"
	"path"
	"strings"

	"github.com/docker/buildx/util/platformutil"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type DeploymentOpt struct {
	Namespace          string
	Name               string
	Image              string
	Replicas           int32
	ServiceAccountName string
	SchedulerName      string

	// Qemu
	Qemu struct {
		// when true, will install binfmt
		Install bool
		Image   string
	}

	BuildkitFlags []string
	// files mounted at /etc/buildkit
	ConfigFiles map[string][]byte

	BuildKitRootVolumeMemory  string
	Rootless                  bool
	NodeSelector              map[string]string
	CustomAnnotations         map[string]string
	CustomLabels              map[string]string
	Tolerations               []corev1.Toleration
	TopologySpreadConstraints []corev1.TopologySpreadConstraint
	RequestsCPU               string
	RequestsMemory            string
	RequestsEphemeralStorage  string
	RequestsPersistentStorage string
	LimitsCPU                 string
	LimitsMemory              string
	LimitsEphemeralStorage    string
	Platforms                 []ocispecs.Platform
	Env                       []corev1.EnvVar // injected into main buildkitd container
}

const (
	containerName             = "buildkitd"
	AnnotationPlatform        = "buildx.docker.com/platform"
	LabelApp                  = "app"
	rootVolumeName            = "buildkit-memory"
	rootVolumePath            = "/var/lib/buildkit"
	persistentVolumeClaimName = "buildkitd"

	probeFailureThreshold = 3
	probePeriodSeconds    = 30
	probeSuccessThreshold = 1
	probeTimeoutSeconds   = 60

	startupProbeFailureThreshold = 24
	startupProbePeriodSeconds    = 5
	startupProbeTimeoutSeconds   = 5
)

type ErrReservedAnnotationPlatform struct{}

func (ErrReservedAnnotationPlatform) Error() string {
	return fmt.Sprintf("the annotation %q is reserved and cannot be customized", AnnotationPlatform)
}

type ErrReservedLabelApp struct{}

func (ErrReservedLabelApp) Error() string {
	return fmt.Sprintf("the label %q is reserved and cannot be customized", LabelApp)
}

func NewDeployment(opt *DeploymentOpt) (d *appsv1.Deployment, s *appsv1.StatefulSet, c []*corev1.ConfigMap, err error) {
	labels := map[string]string{
		LabelApp: opt.Name,
	}
	annotations := map[string]string{}
	replicas := opt.Replicas
	privileged := true
	args := opt.BuildkitFlags
	if _, ok := opt.ConfigFiles["buildkitd.toml"]; ok {
		// Rootless BuildKit uses a different default config directory.
		// Keep user flags last so an explicit --config takes precedence.
		args = append([]string{"--config", "/etc/buildkit/buildkitd.toml"}, args...)
	}

	if len(opt.Platforms) > 0 {
		annotations[AnnotationPlatform] = strings.Join(platformutil.Format(opt.Platforms), ",")
	}

	for k, v := range opt.CustomAnnotations {
		if k == AnnotationPlatform {
			return nil, nil, nil, ErrReservedAnnotationPlatform{}
		}
		annotations[k] = v
	}

	for k, v := range opt.CustomLabels {
		if k == LabelApp {
			return nil, nil, nil, ErrReservedLabelApp{}
		}
		labels[k] = v
	}

	probeHandlerCommand := []string{"buildctl", "debug", "workers"}
	podTemplate := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			ServiceAccountName:        opt.ServiceAccountName,
			SchedulerName:             opt.SchedulerName,
			TopologySpreadConstraints: opt.TopologySpreadConstraints,
			Containers: []corev1.Container{
				{
					Name:  containerName,
					Image: opt.Image,
					Args:  args,
					SecurityContext: &corev1.SecurityContext{
						Privileged: &privileged,
					},
					StartupProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							Exec: &corev1.ExecAction{
								Command: probeHandlerCommand,
							},
						},
						FailureThreshold: startupProbeFailureThreshold,
						PeriodSeconds:    startupProbePeriodSeconds,
						SuccessThreshold: probeSuccessThreshold,
						TimeoutSeconds:   startupProbeTimeoutSeconds,
					},
					ReadinessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							Exec: &corev1.ExecAction{
								Command: probeHandlerCommand,
							},
						},
						FailureThreshold: probeFailureThreshold,
						PeriodSeconds:    probePeriodSeconds,
						SuccessThreshold: probeSuccessThreshold,
						TimeoutSeconds:   probeTimeoutSeconds,
					},
					LivenessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							Exec: &corev1.ExecAction{
								Command: probeHandlerCommand,
							},
						},
						FailureThreshold: probeFailureThreshold,
						PeriodSeconds:    probePeriodSeconds,
						SuccessThreshold: probeSuccessThreshold,
						TimeoutSeconds:   probeTimeoutSeconds,
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{},
						Limits:   corev1.ResourceList{},
					},
				},
			},
		},
	}

	meta := metav1.ObjectMeta{
		Namespace:   opt.Namespace,
		Name:        opt.Name,
		Labels:      labels,
		Annotations: annotations,
	}

	for _, cfg := range splitConfigFiles(opt.ConfigFiles) {
		cc := &corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				APIVersion: corev1.SchemeGroupVersion.String(),
				Kind:       "ConfigMap",
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   opt.Namespace,
				Name:        opt.Name + "-" + cfg.name,
				Annotations: annotations,
			},
			Data: cfg.files,
		}

		podTemplate.Spec.Containers[0].VolumeMounts = append(podTemplate.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      cfg.name,
			MountPath: path.Join("/etc/buildkit", cfg.path),
		})

		podTemplate.Spec.Volumes = append(podTemplate.Spec.Volumes, corev1.Volume{
			Name: cfg.name,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: cc.Name,
					},
				},
			},
		})
		c = append(c, cc)
	}

	if opt.Qemu.Install {
		podTemplate.Spec.InitContainers = []corev1.Container{
			{
				Name:  "qemu",
				Image: opt.Qemu.Image,
				Args:  []string{"--install", "all"},
				SecurityContext: &corev1.SecurityContext{
					Privileged: &privileged,
				},
			},
		}
	}

	if opt.Rootless {
		if err := toRootless(&podTemplate, opt.BuildKitRootVolumeMemory); err != nil {
			return nil, nil, nil, err
		}
	}

	if len(opt.NodeSelector) > 0 {
		podTemplate.Spec.NodeSelector = opt.NodeSelector
	}

	if len(opt.Tolerations) > 0 {
		podTemplate.Spec.Tolerations = opt.Tolerations
	}

	if opt.RequestsCPU != "" {
		reqCPU, err := resource.ParseQuantity(opt.RequestsCPU)
		if err != nil {
			return nil, nil, nil, err
		}
		podTemplate.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = reqCPU
	}

	if opt.RequestsMemory != "" {
		reqMemory, err := resource.ParseQuantity(opt.RequestsMemory)
		if err != nil {
			return nil, nil, nil, err
		}
		podTemplate.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = reqMemory
	}

	if opt.RequestsEphemeralStorage != "" {
		reqStorage, err := resource.ParseQuantity(opt.RequestsEphemeralStorage)
		if err != nil {
			return nil, nil, nil, err
		}
		podTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceEphemeralStorage] = reqStorage
	}

	if opt.LimitsCPU != "" {
		limCPU, err := resource.ParseQuantity(opt.LimitsCPU)
		if err != nil {
			return nil, nil, nil, err
		}
		podTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = limCPU
	}

	if opt.LimitsMemory != "" {
		limMemory, err := resource.ParseQuantity(opt.LimitsMemory)
		if err != nil {
			return nil, nil, nil, err
		}
		podTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = limMemory
	}

	if opt.LimitsEphemeralStorage != "" {
		limStorage, err := resource.ParseQuantity(opt.LimitsEphemeralStorage)
		if err != nil {
			return nil, nil, nil, err
		}
		podTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceEphemeralStorage] = limStorage
	}

	if opt.BuildKitRootVolumeMemory != "" && !opt.Rootless {
		buildKitRootVolumeMemory, err := resource.ParseQuantity(opt.BuildKitRootVolumeMemory)
		if err != nil {
			return nil, nil, nil, err
		}
		// A persistent volume takes precedence at the same mount path.
		if !opt.IsPersistentStorage() {
			podTemplate.Spec.Volumes = append(podTemplate.Spec.Volumes, corev1.Volume{
				Name: rootVolumeName,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{
						Medium:    corev1.StorageMediumMemory,
						SizeLimit: &buildKitRootVolumeMemory,
					},
				},
			})
			container := &podTemplate.Spec.Containers[0]
			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
				Name:      rootVolumeName,
				MountPath: rootVolumePath,
			})
		}
	}

	if len(opt.Env) > 0 {
		podTemplate.Spec.Containers[0].Env = append(podTemplate.Spec.Containers[0].Env, opt.Env...)
	}

	if opt.IsPersistentStorage() {
		s = &appsv1.StatefulSet{
			TypeMeta: metav1.TypeMeta{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "StatefulSet",
			},
			ObjectMeta: meta,
			Spec: appsv1.StatefulSetSpec{
				ServiceName:         "buildkitd",
				PodManagementPolicy: appsv1.ParallelPodManagement,
				Replicas:            &replicas,
				Selector: &metav1.LabelSelector{
					MatchLabels: labels,
				},
				Template: podTemplate,
			},
		}

		if err := setupPersistentStorage(s, opt); err != nil {
			return nil, nil, nil, err
		}
	} else {
		d = &appsv1.Deployment{
			TypeMeta: metav1.TypeMeta{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "Deployment",
			},
			ObjectMeta: meta,
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{
					MatchLabels: labels,
				},
				Template: podTemplate,
			},
		}
	}

	return
}

func (opt *DeploymentOpt) IsPersistentStorage() bool {
	return opt.RequestsPersistentStorage != ""
}

func setupPersistentStorage(s *appsv1.StatefulSet, opt *DeploymentOpt) error {
	reqStorage, err := resource.ParseQuantity(opt.RequestsPersistentStorage)
	if err != nil {
		return err
	}

	// Rootless already sets up the data mount.
	if !opt.Rootless {
		container := &s.Spec.Template.Spec.Containers[0]
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      persistentVolumeClaimName,
			MountPath: rootVolumePath,
		})
	}

	s.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: persistentVolumeClaimName,
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: reqStorage,
					},
				},
			},
		},
	}
	return nil
}

func toRootless(p *corev1.PodTemplateSpec, buildKitRootVolumeMemory string) error {
	p.Spec.Containers[0].Args = append(
		p.Spec.Containers[0].Args,
		"--oci-worker-no-process-sandbox",
	)
	p.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		AppArmorProfile: &corev1.AppArmorProfile{
			Type: corev1.AppArmorProfileTypeUnconfined,
		},
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeUnconfined,
		},
	}

	// Remove any custom legacy annotation that could conflict with the profile.
	delete(p.Annotations, "container.apparmor.security.beta.kubernetes.io/"+containerName)

	// Dockerfile has `VOLUME /home/user/.local/share/buildkit` by default too,
	// but the default VOLUME does not work with rootless on Google's Container-Optimized OS
	// as it is mounted with `nosuid,nodev`.
	// https://github.com/moby/buildkit/issues/879#issuecomment-1240347038
	// https://github.com/moby/buildkit/pull/3097
	const emptyDirVolName = persistentVolumeClaimName
	p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      emptyDirVolName,
		MountPath: "/home/user/.local/share/buildkit",
	})
	emptyDir := &corev1.EmptyDirVolumeSource{}
	if buildKitRootVolumeMemory != "" {
		mem, err := resource.ParseQuantity(buildKitRootVolumeMemory)
		if err != nil {
			return err
		}
		emptyDir.Medium = corev1.StorageMediumMemory
		emptyDir.SizeLimit = &mem
	}
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{
		Name: emptyDirVolName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: emptyDir,
		},
	})

	return nil
}

type config struct {
	name  string
	path  string
	files map[string]string
}

func splitConfigFiles(m map[string][]byte) []config {
	var c []config
	idx := map[string]int{}
	nameIdx := 0
	for k, v := range m {
		dir := path.Dir(k)
		i, ok := idx[dir]
		if !ok {
			idx[dir] = len(c)
			i = len(c)
			name := "config"
			if dir != "." {
				nameIdx++
				name = fmt.Sprintf("%s-%d", name, nameIdx)
			}
			c = append(c, config{
				path:  dir,
				name:  name,
				files: map[string]string{},
			})
		}
		c[i].files[path.Base(k)] = string(v)
	}
	return c
}
