package manifest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestConfigFile(t *testing.T) {
	for _, rootless := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			files map[string][]byte
			flags []string
			want  []string
		}{
			{
				name:  "no config",
				flags: []string{"--debug"},
				want:  []string{"--debug"},
			},
			{
				name:  "certificate only",
				files: map[string][]byte{"certs/registry/ca.pem": []byte("certificate")},
				flags: []string{"--debug"},
				want:  []string{"--debug"},
			},
			{
				name:  "config",
				files: map[string][]byte{"buildkitd.toml": []byte("debug = true")},
				flags: []string{"--debug"},
				want:  []string{"--config", "/etc/buildkit/buildkitd.toml", "--debug"},
			},
			{
				name:  "explicit config",
				files: map[string][]byte{"buildkitd.toml": []byte("debug = true")},
				flags: []string{"--config", "/custom/buildkitd.toml"},
				want:  []string{"--config", "/etc/buildkit/buildkitd.toml", "--config", "/custom/buildkitd.toml"},
			},
		} {
			t.Run(fmt.Sprintf("rootless=%t/%s", rootless, tc.name), func(t *testing.T) {
				opt := newBaseOpt()
				opt.Rootless = rootless
				opt.ConfigFiles = tc.files
				opt.BuildkitFlags = tc.flags
				d, _, configs, err := NewDeployment(opt)
				require.NoError(t, err)
				container := d.Spec.Template.Spec.Containers[0]
				want := tc.want
				if rootless {
					want = append(want, "--oci-worker-no-process-sandbox")
				}
				require.Equal(t, want, container.Args)
				if data, ok := tc.files["buildkitd.toml"]; ok {
					mount := findVolumeMount(container.VolumeMounts, "/etc/buildkit")
					require.NotNil(t, mount)
					volume := findVolume(d.Spec.Template.Spec.Volumes, mount.Name)
					require.NotNil(t, volume)
					require.NotNil(t, volume.ConfigMap)
					require.Len(t, configs, 1)
					require.Equal(t, configs[0].Name, volume.ConfigMap.Name)
					require.Equal(t, string(data), configs[0].Data["buildkitd.toml"])
				}
			})
		}
	}
}

func newBaseOpt() *DeploymentOpt {
	return &DeploymentOpt{
		Namespace: "test-ns",
		Name:      "test",
		Image:     "moby/buildkit:latest",
		Replicas:  1,
	}
}

func findVolumeMount(mounts []corev1.VolumeMount, mountPath string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].MountPath == mountPath {
			return &mounts[i]
		}
	}
	return nil
}

func findVolume(volumes []corev1.Volume, name string) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}

func TestRootlessSecurityContext(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		name := "deployment"
		if persistent {
			name = "statefulset"
		}
		t.Run(name, func(t *testing.T) {
			opt := newBaseOpt()
			opt.Rootless = true
			opt.CustomAnnotations = map[string]string{
				"example.com/custom": "value",
				"container.apparmor.security.beta.kubernetes.io/" + containerName: "runtime/default",
			}
			if persistent {
				opt.RequestsPersistentStorage = "1Gi"
			}

			d, s, _, err := NewDeployment(opt)
			require.NoError(t, err)
			var pod corev1.PodTemplateSpec
			if persistent {
				require.NotNil(t, s)
				pod = s.Spec.Template
			} else {
				require.NotNil(t, d)
				pod = d.Spec.Template
			}

			require.Equal(t, &corev1.SecurityContext{
				AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
				SeccompProfile:  &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
			}, pod.Spec.Containers[0].SecurityContext)
			require.Equal(t, "value", pod.Annotations["example.com/custom"])
			require.NotContains(t, pod.Annotations, "container.apparmor.security.beta.kubernetes.io/"+containerName)
		})
	}
}

func TestRootlessMemoryVolume(t *testing.T) {
	opt := newBaseOpt()
	opt.Rootless = true
	opt.BuildKitRootVolumeMemory = "1Gi"

	d, _, _, err := NewDeployment(opt)
	require.NoError(t, err)
	require.NotNil(t, d)

	podSpec := d.Spec.Template.Spec
	container := podSpec.Containers[0]

	const rootlessDataPath = "/home/user/.local/share/buildkit"
	vm := findVolumeMount(container.VolumeMounts, rootlessDataPath)
	require.NotNil(t, vm, "expected volume mount at %s", rootlessDataPath)

	vol := findVolume(podSpec.Volumes, vm.Name)
	require.NotNil(t, vol, "expected volume with name %q", vm.Name)
	require.NotNil(t, vol.EmptyDir, "expected EmptyDir volume source")
	require.Equal(t, corev1.StorageMediumMemory, vol.EmptyDir.Medium,
		"rootless EmptyDir should use memory medium when BuildKitRootVolumeMemory is set")
	require.NotNil(t, vol.EmptyDir.SizeLimit,
		"rootless EmptyDir should have a SizeLimit when BuildKitRootVolumeMemory is set")
	require.Equal(t, "1Gi", vol.EmptyDir.SizeLimit.String())

	// /var/lib/buildkit is unused in rootless mode; no mount or volume should appear.
	vm2 := findVolumeMount(container.VolumeMounts, rootVolumePath)
	require.Nil(t, vm2, "rootless mode should not mount %s", rootVolumePath)

	vol2 := findVolume(podSpec.Volumes, rootVolumeName)
	require.Nil(t, vol2, "rootless mode should not create a separate %q volume", rootVolumeName)
}

func TestRootlessNoMemoryVolume(t *testing.T) {
	opt := newBaseOpt()
	opt.Rootless = true

	d, _, _, err := NewDeployment(opt)
	require.NoError(t, err)
	require.NotNil(t, d)

	podSpec := d.Spec.Template.Spec
	container := podSpec.Containers[0]

	const rootlessDataPath = "/home/user/.local/share/buildkit"
	vm := findVolumeMount(container.VolumeMounts, rootlessDataPath)
	require.NotNil(t, vm, "expected volume mount at %s", rootlessDataPath)

	vol := findVolume(podSpec.Volumes, vm.Name)
	require.NotNil(t, vol)
	require.NotNil(t, vol.EmptyDir)
	require.Equal(t, corev1.StorageMediumDefault, vol.EmptyDir.Medium,
		"rootless EmptyDir should use default medium when BuildKitRootVolumeMemory is not set")
	require.Nil(t, vol.EmptyDir.SizeLimit)
}

func TestNonRootlessMemoryVolume(t *testing.T) {
	opt := newBaseOpt()
	opt.BuildKitRootVolumeMemory = "2Gi"
	opt.CustomAnnotations = map[string]string{
		"container.apparmor.security.beta.kubernetes.io/" + containerName: "runtime/default",
	}

	d, _, _, err := NewDeployment(opt)
	require.NoError(t, err)
	require.NotNil(t, d)

	podSpec := d.Spec.Template.Spec
	container := podSpec.Containers[0]
	require.NotNil(t, container.SecurityContext.Privileged)
	require.True(t, *container.SecurityContext.Privileged)
	require.Nil(t, container.SecurityContext.AppArmorProfile)
	require.Equal(t, opt.CustomAnnotations, d.Spec.Template.Annotations)

	vm := findVolumeMount(container.VolumeMounts, rootVolumePath)
	require.NotNil(t, vm, "expected volume mount at %s", rootVolumePath)

	vol := findVolume(podSpec.Volumes, rootVolumeName)
	require.NotNil(t, vol)
	require.NotNil(t, vol.EmptyDir)
	require.Equal(t, corev1.StorageMediumMemory, vol.EmptyDir.Medium)
	require.NotNil(t, vol.EmptyDir.SizeLimit)
	require.Equal(t, "2Gi", vol.EmptyDir.SizeLimit.String())
}

func TestPersistentStorageMounts(t *testing.T) {
	for _, memory := range []string{"", "2Gi"} {
		t.Run(fmt.Sprintf("memory=%q", memory), func(t *testing.T) {
			opt := newBaseOpt()
			opt.RequestsPersistentStorage = "1Gi"
			opt.BuildKitRootVolumeMemory = memory
			opt.ConfigFiles = map[string][]byte{
				"buildkitd.toml":        []byte("debug = true"),
				"certs/registry/ca.pem": []byte("certificate"),
			}

			_, s, _, err := NewDeployment(opt)
			require.NoError(t, err)
			require.NotNil(t, s)
			pod := s.Spec.Template.Spec
			mounts := pod.Containers[0].VolumeMounts
			for _, path := range []string{"/etc/buildkit", "/etc/buildkit/certs/registry"} {
				mount := findVolumeMount(mounts, path)
				require.NotNil(t, mount, "missing mount at %s", path)
				vol := findVolume(pod.Volumes, mount.Name)
				require.NotNil(t, vol)
				require.NotNil(t, vol.ConfigMap)
			}

			require.Len(t, mounts, 3)
			data := findVolumeMount(mounts, rootVolumePath)
			require.NotNil(t, data)
			require.Len(t, s.Spec.VolumeClaimTemplates, 1)
			require.Equal(t, s.Spec.VolumeClaimTemplates[0].Name, data.Name)
			require.Nil(t, findVolume(pod.Volumes, rootVolumeName))
		})
	}

	t.Run("invalid memory", func(t *testing.T) {
		opt := newBaseOpt()
		opt.RequestsPersistentStorage = "1Gi"
		opt.BuildKitRootVolumeMemory = "invalid"
		_, _, _, err := NewDeployment(opt)
		require.Error(t, err)
	})
}

func TestProbes(t *testing.T) {
	d, _, _, err := NewDeployment(newBaseOpt())
	require.NoError(t, err)
	require.NotNil(t, d)

	container := d.Spec.Template.Spec.Containers[0]
	require.NotNil(t, container.StartupProbe)
	require.Equal(t, int32(startupProbePeriodSeconds), container.StartupProbe.PeriodSeconds)
	require.Equal(t, int32(startupProbeFailureThreshold), container.StartupProbe.FailureThreshold)
	require.Equal(t, int32(startupProbeTimeoutSeconds), container.StartupProbe.TimeoutSeconds)

	// An initial delay would make kubelet skip the readiness check it
	// triggers right after the startup probe succeeds.
	require.Zero(t, container.ReadinessProbe.InitialDelaySeconds)
	require.Zero(t, container.LivenessProbe.InitialDelaySeconds)
}
