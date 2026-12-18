package kubernetes

import (
	"context"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/docker/buildx/driver"
	"github.com/docker/buildx/driver/bkimage"
	ctxkube "github.com/docker/buildx/driver/kubernetes/context"
	"github.com/docker/buildx/driver/kubernetes/kubeclient"
	"github.com/docker/buildx/driver/kubernetes/manifest"
	"github.com/docker/buildx/driver/kubernetes/podchooser"
	dockerclient "github.com/moby/moby/client"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
)

const (
	prioritySupported   = 40
	priorityUnsupported = 80
	defaultTimeout      = 120 * time.Second
	buildkitdConfigFile = "buildkitd.toml"
)

// buildkitFlags points buildkitd at the mounted config. The rootless image
// does not read /etc/buildkit by default, so without --config the file is
// ignored. User flags come after and can override this.
func buildkitFlags(cfg driver.InitConfig) []string {
	flags := cfg.BuildkitdFlags
	if _, ok := cfg.Files[buildkitdConfigFile]; !ok {
		return flags
	}
	return append([]string{"--config", "/etc/buildkit/" + buildkitdConfigFile}, flags...)
}

type ClientConfig interface {
	ClientConfig() (*rest.Config, error)
	Namespace() (string, bool, error)
}

type ClientConfigInCluster struct{}

func (k ClientConfigInCluster) ClientConfig() (*rest.Config, error) {
	return rest.InClusterConfig()
}

func (k ClientConfigInCluster) Namespace() (string, bool, error) {
	namespace, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(namespace)), true, nil
}

func init() {
	driver.Register(&factory{})
}

type factory struct {
	cc ClientConfig // used for testing
}

func (*factory) Name() string {
	return DriverName
}

func (*factory) Usage() string {
	return DriverName
}

func (*factory) Priority(ctx context.Context, endpoint string, api dockerclient.APIClient, dialMeta map[string][]string) int {
	if api == nil {
		return priorityUnsupported
	}
	return prioritySupported
}

func (f *factory) New(ctx context.Context, cfg driver.InitConfig) (driver.Driver, error) {
	var err error
	var cc ClientConfig
	if f.cc != nil {
		cc = f.cc
	} else {
		cc, err = ctxkube.ConfigFromEndpoint(cfg.EndpointAddr, cfg.ContextStore)
		if err != nil {
			// err is returned if cfg.EndpointAddr is non-context name like "unix:///var/run/docker.sock".
			// try again with name="default".
			// FIXME(@AkihiroSuda): cfg should retain real context name.
			cc, err = ctxkube.ConfigFromEndpoint("default", cfg.ContextStore)
			if err != nil {
				logrus.Error(err)
			}
		}
		tryToUseConfigInCluster := false
		if cc == nil {
			tryToUseConfigInCluster = true
		} else {
			if _, err := cc.ClientConfig(); err != nil {
				tryToUseConfigInCluster = true
			}
		}
		if tryToUseConfigInCluster {
			ccInCluster := ClientConfigInCluster{}
			if _, err := ccInCluster.ClientConfig(); err == nil {
				logrus.Debug("using kube config in cluster")
				cc = ccInCluster
			}
		}
		if cc == nil {
			return nil, errors.Errorf("%s driver requires kubernetes API access", DriverName)
		}
	}

	deploymentName, err := buildxNameToDeploymentName(cfg.Name)
	if err != nil {
		return nil, err
	}
	namespace, _, err := cc.Namespace()
	if err != nil {
		return nil, errors.Wrap(err, "cannot determine Kubernetes namespace, specify manually")
	}
	restClientConfig, err := cc.ClientConfig()
	if err != nil {
		return nil, err
	}

	d := &Driver{
		factory:      f,
		clientConfig: cc,
		InitConfig:   cfg,
	}

	deploymentOpt, loadbalance, namespace, defaultLoad, timeout, err := f.processDriverOpts(deploymentName, namespace, cfg)
	if nil != err {
		return nil, err
	}

	d.defaultLoad = defaultLoad
	d.timeout = timeout

	d.deployment, d.statefulSet, d.configMaps, err = manifest.NewDeployment(deploymentOpt)
	if err != nil {
		return nil, err
	}

	d.minReplicas = int(deploymentOpt.Replicas)

	clients, err := kubeclient.New(restClientConfig, namespace)
	if err != nil {
		return nil, err
	}
	d.deploymentClient = clients.Deployments
	d.statefulSetClient = clients.StatefulSets
	d.podClient = clients.Pods
	d.configMapClient = clients.ConfigMaps

	switch loadbalance {
	case LoadbalanceSticky:
		d.podChooser = &podchooser.StickyPodChooser{
			Key:         cfg.ContextPathHash,
			PodClient:   d.podClient,
			Deployment:  d.deployment,
			StatefulSet: d.statefulSet,
		}
	case LoadbalanceRandom:
		d.podChooser = &podchooser.RandomPodChooser{
			PodClient:   d.podClient,
			Deployment:  d.deployment,
			StatefulSet: d.statefulSet,
		}
	}
	d.loadbalance = loadbalance
	return d, nil
}

func (f *factory) processDriverOpts(deploymentName string, namespace string, cfg driver.InitConfig) (*manifest.DeploymentOpt, string, string, bool, time.Duration, error) {
	deploymentOpt := &manifest.DeploymentOpt{
		Name:          deploymentName,
		Image:         bkimage.DefaultImage,
		Replicas:      1,
		BuildkitFlags: buildkitFlags(cfg),
		Rootless:      false,
		Platforms:     cfg.Platforms,
		ConfigFiles:   cfg.Files,
	}

	defaultLoad := false
	timeout := defaultTimeout
	deploymentOpt.Qemu.Image = bkimage.QemuImage
	loadbalance := LoadbalanceSticky
	var err error
	spread := corev1.TopologySpreadConstraint{
		MaxSkew:           1,
		WhenUnsatisfiable: corev1.ScheduleAnyway,
		LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{manifest.LabelApp: deploymentName}},
	}
	spreadEnabled := false

	for k, v := range cfg.DriverOpts {
		switch {
		case strings.HasPrefix(k, "topology-spread."):
			spreadEnabled = true
			switch k {
			case "topology-spread.topologyKey":
				if problems := content.IsLabelKey(v); len(problems) > 0 {
					return nil, "", "", false, 0, errors.Errorf("invalid %s: %s", k, strings.Join(problems, "; "))
				}
				spread.TopologyKey = v
			case "topology-spread.maxSkew":
				n, err := strconv.ParseInt(v, 10, 32)
				if err != nil || n <= 0 {
					return nil, "", "", false, 0, errors.Errorf("invalid %s %q: expected a positive 32-bit integer", k, v)
				}
				spread.MaxSkew = int32(n)
			case "topology-spread.whenUnsatisfiable":
				if v != string(corev1.ScheduleAnyway) && v != string(corev1.DoNotSchedule) {
					return nil, "", "", false, 0, errors.Errorf("invalid %s %q: expected ScheduleAnyway or DoNotSchedule", k, v)
				}
				spread.WhenUnsatisfiable = corev1.UnsatisfiableConstraintAction(v)
			case "topology-spread.labelSelector":
				if strings.TrimSpace(v) == "" {
					return nil, "", "", false, 0, errors.Errorf("%s must not be empty", k)
				}
				spread.LabelSelector, err = metav1.ParseToLabelSelector(v)
				if err != nil {
					return nil, "", "", false, 0, errors.Wrapf(err, "invalid %s", k)
				}
			default:
				return nil, "", "", false, 0, errors.Errorf("invalid driver option %s for driver %s", k, DriverName)
			}
		case k == "image":
			if v != "" {
				deploymentOpt.Image = v
			}
		case k == "namespace":
			namespace = v
		case k == "replicas":
			r, err := strconv.ParseInt(v, 10, 32)
			if err != nil {
				return nil, "", "", false, 0, err
			}
			deploymentOpt.Replicas = int32(r)
		case k == "requests.cpu":
			deploymentOpt.RequestsCPU = v
		case k == "requests.memory":
			deploymentOpt.RequestsMemory = v
		case k == "requests.ephemeral-storage":
			deploymentOpt.RequestsEphemeralStorage = v
		case k == "persistent-volume-claim.requests.storage":
			deploymentOpt.RequestsPersistentStorage = v
		case k == "limits.cpu":
			deploymentOpt.LimitsCPU = v
		case k == "limits.memory":
			deploymentOpt.LimitsMemory = v
		case k == "limits.ephemeral-storage":
			deploymentOpt.LimitsEphemeralStorage = v
		case k == "rootless":
			deploymentOpt.Rootless, err = strconv.ParseBool(v)
			if err != nil {
				return nil, "", "", false, 0, err
			}
			if _, isImage := cfg.DriverOpts["image"]; !isImage {
				deploymentOpt.Image = bkimage.DefaultRootlessImage
			}
		case k == "schedulername":
			deploymentOpt.SchedulerName = v
		case k == "serviceaccount":
			deploymentOpt.ServiceAccountName = v
		case k == "nodeselector":
			deploymentOpt.NodeSelector, err = splitMultiValues(v, ",", "=")
			if err != nil {
				return nil, "", "", false, 0, errors.Wrap(err, "cannot parse node selector")
			}
		case k == "annotations":
			deploymentOpt.CustomAnnotations, err = splitMultiValues(v, ",", "=")
			if err != nil {
				return nil, "", "", false, 0, errors.Wrap(err, "cannot parse annotations")
			}
		case k == "labels":
			deploymentOpt.CustomLabels, err = splitMultiValues(v, ",", "=")
			if err != nil {
				return nil, "", "", false, 0, errors.Wrap(err, "cannot parse labels")
			}
		case k == "tolerations":
			ts := strings.Split(v, ";")
			deploymentOpt.Tolerations = []corev1.Toleration{}
			for i := range ts {
				kvs := strings.Split(ts[i], ",")

				t := corev1.Toleration{}

				for j := range kvs {
					kv := strings.Split(kvs[j], "=")
					if len(kv) == 2 {
						switch kv[0] {
						case "key":
							t.Key = kv[1]
						case "operator":
							t.Operator = corev1.TolerationOperator(kv[1])
						case "value":
							t.Value = kv[1]
						case "effect":
							t.Effect = corev1.TaintEffect(kv[1])
						case "tolerationSeconds":
							c, err := strconv.Atoi(kv[1])
							if nil != err {
								return nil, "", "", false, 0, err
							}
							c64 := int64(c)
							t.TolerationSeconds = &c64
						default:
							return nil, "", "", false, 0, errors.Errorf("invalid tolaration %q", v)
						}
					}
				}

				deploymentOpt.Tolerations = append(deploymentOpt.Tolerations, t)
			}
		case k == "loadbalance":
			switch v {
			case LoadbalanceSticky, LoadbalanceRandom:
				loadbalance = v
			default:
				return nil, "", "", false, 0, errors.Errorf("invalid loadbalance %q", v)
			}
		case k == "qemu.install":
			deploymentOpt.Qemu.Install, err = strconv.ParseBool(v)
			if err != nil {
				return nil, "", "", false, 0, err
			}
		case k == "qemu.image":
			if v != "" {
				deploymentOpt.Qemu.Image = v
			}
		case k == "buildkit-root-volume-memory":
			if v != "" {
				deploymentOpt.BuildKitRootVolumeMemory = v
			}
		case k == "default-load":
			defaultLoad, err = strconv.ParseBool(v)
			if err != nil {
				return nil, "", "", false, 0, err
			}
		case k == "timeout":
			timeout, err = time.ParseDuration(v)
			if err != nil {
				return nil, "", "", false, 0, errors.Wrap(err, "cannot parse timeout")
			}
		case strings.HasPrefix(k, "env."):
			envName := strings.TrimPrefix(k, "env.")
			if envName == "" {
				return nil, "", "", false, 0, errors.Errorf("invalid env option %q, expecting env.FOO=bar", k)
			}
			deploymentOpt.Env = append(deploymentOpt.Env, corev1.EnvVar{Name: envName, Value: v})
		default:
			return nil, "", "", false, 0, errors.Errorf("invalid driver option %s for driver %s", k, DriverName)
		}
	}
	if spreadEnabled {
		if spread.TopologyKey == "" {
			return nil, "", "", false, 0, errors.New("topology-spread.topologyKey is required")
		}
		selector, err := metav1.LabelSelectorAsSelector(spread.LabelSelector)
		if err != nil {
			return nil, "", "", false, 0, err
		}
		podLabels := labels.Set{manifest.LabelApp: deploymentName}
		maps.Copy(podLabels, deploymentOpt.CustomLabels)
		if !selector.Matches(podLabels) {
			return nil, "", "", false, 0, errors.New("topology-spread.labelSelector must match the builder pod labels")
		}
		deploymentOpt.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{spread}
	}
	return deploymentOpt, loadbalance, namespace, defaultLoad, timeout, nil
}

func splitMultiValues(in string, itemsep string, kvsep string) (map[string]string, error) {
	kvs := strings.Split(strings.Trim(in, `"`), itemsep)
	s := map[string]string{}
	for i := range kvs {
		kv := strings.Split(kvs[i], kvsep)
		if len(kv) != 2 {
			return nil, errors.Errorf("invalid key-value pair: %s", kvs[i])
		}
		s[kv[0]] = kv[1]
	}
	return s, nil
}

func (f *factory) AllowsInstances() bool {
	return true
}

// buildxNameToDeploymentName converts buildx name to Kubernetes Deployment name.
//
// eg. "buildx_buildkit_loving_mendeleev0" -> "loving-mendeleev0"
func buildxNameToDeploymentName(bx string) (string, error) {
	// TODO: commands.util.go should not pass "buildx_buildkit_" prefix to drivers
	s, err := driver.ParseBuilderName(bx)
	if err != nil {
		return "", err
	}
	s = strings.ReplaceAll(s, "_", "-")
	return s, nil
}
