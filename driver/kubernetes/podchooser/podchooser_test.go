package podchooser

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// fakePodClient is a fake kubeclient.PodClient returning a fixed pod list. It
// stands in for the real pod API so that the filtering in ListRunningPods can be
// tested without a Kubernetes API server. The label selector is not honored:
// callers pass exactly the pods they want the selector to have matched.
type fakePodClient struct {
	pods []corev1.Pod
	err  error
	list func() (*corev1.PodList, error)
}

func (f *fakePodClient) List(_ context.Context, _ metav1.ListOptions) (*corev1.PodList, error) {
	if f.list != nil {
		return f.list()
	}
	if f.err != nil {
		return nil, f.err
	}
	return &corev1.PodList{Items: f.pods}, nil
}

func (f *fakePodClient) RESTClient() rest.Interface {
	panic("unimplemented")
}

func newDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "buildkit", Namespace: "test-ns"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "buildkit"},
			},
		},
	}
}

func newPod(name string, phase corev1.PodPhase) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns"},
		Status:     corev1.PodStatus{Phase: phase, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

// terminating marks a pod as deleted the way the API server does: the pod keeps
// its phase and its containers keep running until the grace period expires.
func terminating(pod corev1.Pod) corev1.Pod {
	now := metav1.NewTime(time.Now())
	pod.DeletionTimestamp = &now
	return pod
}

func podNames(pods []*corev1.Pod) []string {
	names := make([]string, 0, len(pods))
	for _, pod := range pods {
		names = append(names, pod.Name)
	}
	return names
}

func TestListRunningPods(t *testing.T) {
	t.Run("skips terminating pods", func(t *testing.T) {
		// A pod that has been marked for deletion stays in the Running phase for
		// the whole of its termination grace period, so the phase alone does not
		// tell us whether it is on its way out.
		client := &fakePodClient{pods: []corev1.Pod{
			newPod("pod-a", corev1.PodRunning),
			terminating(newPod("pod-b", corev1.PodRunning)),
			newPod("pod-c", corev1.PodRunning),
		}}

		pods, err := ListRunningPods(context.Background(), client, newDeployment(), nil)
		require.NoError(t, err)
		require.Equal(t, []string{"pod-a", "pod-c"}, podNames(pods))
	})

	t.Run("keeps the last pod that is not terminating", func(t *testing.T) {
		client := &fakePodClient{pods: []corev1.Pod{
			terminating(newPod("pod-a", corev1.PodRunning)),
			newPod("pod-b", corev1.PodRunning),
		}}

		pods, err := ListRunningPods(context.Background(), client, newDeployment(), nil)
		require.NoError(t, err)
		require.Equal(t, []string{"pod-b"}, podNames(pods))
	})

	t.Run("returns nothing when every pod is terminating", func(t *testing.T) {
		client := &fakePodClient{pods: []corev1.Pod{
			terminating(newPod("pod-a", corev1.PodRunning)),
			terminating(newPod("pod-b", corev1.PodRunning)),
		}}

		pods, err := ListRunningPods(context.Background(), client, newDeployment(), nil)
		require.NoError(t, err)
		require.Empty(t, pods)
	})

	t.Run("skips pods that are not running", func(t *testing.T) {
		client := &fakePodClient{pods: []corev1.Pod{
			newPod("pod-a", corev1.PodPending),
			newPod("pod-b", corev1.PodRunning),
			newPod("pod-c", corev1.PodSucceeded),
			newPod("pod-d", corev1.PodFailed),
		}}

		pods, err := ListRunningPods(context.Background(), client, newDeployment(), nil)
		require.NoError(t, err)
		require.Equal(t, []string{"pod-b"}, podNames(pods))
	})

	t.Run("sorts pods by name", func(t *testing.T) {
		client := &fakePodClient{pods: []corev1.Pod{
			newPod("pod-c", corev1.PodRunning),
			newPod("pod-a", corev1.PodRunning),
			newPod("pod-b", corev1.PodRunning),
		}}

		pods, err := ListRunningPods(context.Background(), client, newDeployment(), nil)
		require.NoError(t, err)
		require.Equal(t, []string{"pod-a", "pod-b", "pod-c"}, podNames(pods))
	})
}

func TestRandomPodChooserSkipsTerminatingPods(t *testing.T) {
	t.Run("never returns a terminating pod", func(t *testing.T) {
		client := &fakePodClient{pods: []corev1.Pod{
			terminating(newPod("pod-a", corev1.PodRunning)),
			newPod("pod-b", corev1.PodRunning),
			terminating(newPod("pod-c", corev1.PodRunning)),
		}}
		pc := &RandomPodChooser{PodClient: client, Deployment: newDeployment()}

		// The choice is random, so repeat: pod-b is the only valid candidate.
		for range 20 {
			pod, err := pc.ChoosePod(context.Background())
			require.NoError(t, err)
			require.Equal(t, "pod-b", pod.Name)
		}
	})

	t.Run("errors when every pod is terminating", func(t *testing.T) {
		client := &fakePodClient{pods: []corev1.Pod{
			terminating(newPod("pod-a", corev1.PodRunning)),
		}}
		pc := &RandomPodChooser{PodClient: client, Deployment: newDeployment()}

		_, err := pc.ChoosePod(context.Background())
		require.EqualError(t, err, "no ready buildkit pods found")
	})
}

func TestStickyPodChooserSkipsTerminatingPods(t *testing.T) {
	t.Run("does not stick to a terminating pod", func(t *testing.T) {
		pods := []corev1.Pod{
			newPod("pod-a", corev1.PodRunning),
			newPod("pod-b", corev1.PodRunning),
			newPod("pod-c", corev1.PodRunning),
		}
		key := "some-context-path-hash"

		// Find the pod this key hashes to while all pods are healthy, then mark
		// exactly that pod terminating: the chooser must pick a different one.
		pc := &StickyPodChooser{Key: key, PodClient: &fakePodClient{pods: pods}, Deployment: newDeployment()}
		chosen, err := pc.ChoosePod(context.Background())
		require.NoError(t, err)

		withTerminating := make([]corev1.Pod, 0, len(pods))
		for _, pod := range pods {
			if pod.Name == chosen.Name {
				pod = terminating(pod)
			}
			withTerminating = append(withTerminating, pod)
		}

		pc = &StickyPodChooser{Key: key, PodClient: &fakePodClient{pods: withTerminating}, Deployment: newDeployment()}
		got, err := pc.ChoosePod(context.Background())
		require.NoError(t, err)
		require.NotEqual(t, chosen.Name, got.Name)
		require.Nil(t, got.DeletionTimestamp)
	})

	t.Run("errors when every pod is terminating", func(t *testing.T) {
		client := &fakePodClient{pods: []corev1.Pod{
			terminating(newPod("pod-a", corev1.PodRunning)),
			terminating(newPod("pod-b", corev1.PodRunning)),
		}}
		pc := &StickyPodChooser{Key: "key", PodClient: client, Deployment: newDeployment()}

		_, err := pc.ChoosePod(context.Background())
		require.EqualError(t, err, "no ready buildkit pods found")
	})
}

func TestChoosersRequireReadiness(t *testing.T) {
	for _, controller := range []struct {
		name        string
		deployment  *appsv1.Deployment
		statefulSet *appsv1.StatefulSet
	}{
		{name: "deployment", deployment: newDeployment()},
		{name: "statefulset", statefulSet: &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Selector: newDeployment().Spec.Selector}}},
	} {
		t.Run(controller.name, func(t *testing.T) {
			for _, mode := range []string{"random", "sticky"} {
				t.Run(mode, func(t *testing.T) {
					for _, condition := range []struct {
						name   string
						status corev1.ConditionStatus
					}{
						{name: "false", status: corev1.ConditionFalse},
						{name: "unknown", status: corev1.ConditionUnknown},
						{name: "missing"},
					} {
						t.Run(condition.name, func(t *testing.T) {
							ctx := context.Background()
							client := &fakePodClient{pods: []corev1.Pod{
								newPod("worker-a", corev1.PodRunning),
								newPod("worker-b", corev1.PodRunning),
							}}
							var chooser PodChooser = &RandomPodChooser{PodClient: client, Deployment: controller.deployment, StatefulSet: controller.statefulSet}
							if mode == "sticky" {
								chooser = &StickyPodChooser{Key: "same-build", PodClient: client, Deployment: controller.deployment, StatefulSet: controller.statefulSet}
							}
							selected, err := chooser.ChoosePod(ctx)
							require.NoError(t, err)
							selectedName := selected.Name
							// In particular, invalidate the worker the sticky key actually selected.
							for i := range client.pods {
								if client.pods[i].Name == selectedName {
									client.pods[i].Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
									if condition.status != "" {
										client.pods[i].Status.Conditions = append(client.pods[i].Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: condition.status})
									}
								}
							}
							for range 20 {
								selected, err = chooser.ChoosePod(ctx)
								require.NoError(t, err)
								require.NotEqual(t, selectedName, selected.Name, "an unready worker must not remain eligible")
							}
							// Never fall back to an unready worker when no eligible one remains.
							client.pods = []corev1.Pod{newPod(selectedName, corev1.PodRunning)}
							client.pods[0].Status.Conditions = nil
							_, err = chooser.ChoosePod(ctx)
							require.EqualError(t, err, "no ready buildkit pods found")
							// Restored readiness makes the same worker eligible again.
							client.pods[0] = newPod(selectedName, corev1.PodRunning)
							selected, err = chooser.ChoosePod(ctx)
							require.NoError(t, err)
							require.Equal(t, selectedName, selected.Name)
						})
					}
				})
			}
		})
	}
}

func TestStickyPodChooserAssignments(t *testing.T) {
	// Expected assignments were generated with serialx/hashring at 22c0c7ab6b1b.
	// Keys matching pod ring positions also cover strict successors and wraparound.
	keys := []string{"", "some-context-path-hash", "/workspace/project", "pod-a-0", "pod-b-0", "pod-c-0", "buildkit-0-0", "buildkit-3-0"}
	for _, tc := range []struct {
		name string
		pods []string
		want []string
	}{
		{
			name: "single pod",
			pods: []string{"pod-a"},
			want: []string{"pod-a", "pod-a", "pod-a", "pod-a", "pod-a", "pod-a", "pod-a", "pod-a"},
		},
		{
			name: "multiple pods",
			pods: []string{"pod-c", "pod-a", "pod-b"},
			want: []string{"pod-a", "pod-a", "pod-a", "pod-b", "pod-c", "pod-a", "pod-a", "pod-a"},
		},
		{
			name: "removed pod",
			pods: []string{"pod-a", "pod-c"},
			want: []string{"pod-a", "pod-a", "pod-a", "pod-c", "pod-c", "pod-a", "pod-a", "pod-a"},
		},
		{
			name: "statefulset pods",
			pods: []string{"buildkit-0", "buildkit-1", "buildkit-2", "buildkit-3"},
			want: []string{"buildkit-2", "buildkit-1", "buildkit-0", "buildkit-2", "buildkit-2", "buildkit-0", "buildkit-1", "buildkit-2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakePodClient{}
			for _, name := range tc.pods {
				client.pods = append(client.pods, newPod(name, corev1.PodRunning))
			}
			pc := &StickyPodChooser{PodClient: client, Deployment: newDeployment()}
			for i, key := range keys {
				pc.Key = key
				pod, err := pc.ChoosePod(context.Background())
				require.NoError(t, err)
				require.Equal(t, tc.want[i], pod.Name, "key=%q", key)
			}
		})
	}
}

func TestStickyPodChooserErrors(t *testing.T) {
	t.Run("no pods", func(t *testing.T) {
		pc := &StickyPodChooser{PodClient: &fakePodClient{}, Deployment: newDeployment()}
		_, err := pc.ChoosePod(context.Background())
		require.EqualError(t, err, "no ready buildkit pods found")
	})
	t.Run("list error", func(t *testing.T) {
		want := errors.New("list failed")
		pc := &StickyPodChooser{PodClient: &fakePodClient{err: want}, Deployment: newDeployment()}
		_, err := pc.ChoosePod(context.Background())
		require.ErrorIs(t, err, want)
	})
}

func TestStickyPodChooserRetriesEmptyList(t *testing.T) {
	listErr := errors.New("retry list failed")
	for _, tc := range []struct {
		name string
		pods []corev1.Pod
		err  error
	}{
		{name: "pod becomes available", pods: []corev1.Pod{newPod("pod-a", corev1.PodRunning)}},
		{name: "still empty"},
		{name: "retry fails", err: listErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &fakePodClient{list: func() (*corev1.PodList, error) {
				calls++
				if calls == 1 {
					return &corev1.PodList{}, nil
				}
				return &corev1.PodList{Items: tc.pods}, tc.err
			}}
			pc := &StickyPodChooser{PodClient: client, Deployment: newDeployment()}
			pod, err := pc.ChoosePod(context.Background())
			require.Equal(t, 2, calls)
			switch {
			case tc.err != nil:
				require.ErrorIs(t, err, tc.err)
			case len(tc.pods) == 0:
				require.EqualError(t, err, "no ready buildkit pods found")
			default:
				require.NoError(t, err)
				require.Equal(t, "pod-a", pod.Name)
			}
		})
	}
}

// BenchmarkStickyPodChooser includes pod filtering and sorting, but replaces
// Kubernetes API requests with a fixed in-memory list.
func BenchmarkStickyPodChooser(b *testing.B) {
	var keys [64]string
	for i := range keys {
		keys[i] = fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "/workspace/project-%d", i)))
	}
	for _, count := range []int{1, 3, 10, 30, 100} {
		b.Run(fmt.Sprintf("pods=%d", count), func(b *testing.B) {
			client := &fakePodClient{}
			for i := range count {
				client.pods = append(client.pods, newPod(fmt.Sprintf("buildkit-%04d", count-i), corev1.PodRunning))
			}
			pc := &StickyPodChooser{PodClient: client, Deployment: newDeployment()}
			i := 0
			b.ReportAllocs()
			for b.Loop() {
				pc.Key = keys[i%len(keys)]
				pod, err := pc.ChoosePod(b.Context())
				if err != nil || pod == nil {
					b.Fatalf("ChoosePod() = %v, %v", pod, err)
				}
				i++
			}
		})
	}
}
