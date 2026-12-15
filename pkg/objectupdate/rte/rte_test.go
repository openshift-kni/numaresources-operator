/*
Copyright 2022.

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

package rte

import (
	"crypto/tls"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	nropv1 "github.com/openshift-kni/numaresources-operator/api/v1"
	objtls "github.com/openshift-kni/numaresources-operator/pkg/objectupdate/tls"
)

var commonArgs = []string{
	"--podresources-socket=unix:///host-var/lib/kubelet/pod-resources/kubelet.sock",
	"--sysfs=/host-sys",
	"--topology-manager-policy=restricted",
	"--topology-manager-scope=pod",
}

var testDs = &appsv1.DaemonSet{
	ObjectMeta: metav1.ObjectMeta{
		Namespace: "test-ns",
		Name:      "test-daemonset",
	},
	Spec: appsv1.DaemonSetSpec{
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "resource-topology-exporter",
						Image: "quay.io/rte/image:test",
						Command: []string{
							"/bin/resource-topology-exporter",
						},
						Args: commonArgs,
					},
					{
						Name:  "pause-container",
						Image: "quay.io/pause/image:test",
					},
				},
			},
		},
	},
}

func TestDaemonSetUserImageSettings(t *testing.T) {
	testCases := []struct {
		name               string
		userImage          string
		builtinImage       string
		expectedImage      string
		expectedPullPolicy corev1.PullPolicy
	}{
		{
			name:               "builtin",
			builtinImage:       "test/rte:builtin",
			expectedImage:      "test/rte:builtin",
			expectedPullPolicy: corev1.PullAlways,
		},
		{
			name:               "custom",
			userImage:          "test/rte:custom",
			expectedImage:      "test/rte:custom",
			expectedPullPolicy: corev1.PullIfNotPresent,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ds := testDs.DeepCopy()
			cnt := &ds.Spec.Template.Spec.Containers[0]
			cnt.ImagePullPolicy = corev1.PullIfNotPresent
			otherContainer := ds.Spec.Template.Spec.Containers[1].DeepCopy()

			if err := DaemonSetUserImageSettings(ds, tc.userImage, tc.builtinImage, corev1.PullAlways); err != nil {
				t.Fatal(err)
			}
			if cnt.Image != tc.expectedImage || cnt.ImagePullPolicy != tc.expectedPullPolicy {
				t.Fatalf("unexpected image settings: %q, %q", cnt.Image, cnt.ImagePullPolicy)
			}
			if !reflect.DeepEqual(&ds.Spec.Template.Spec.Containers[1], otherContainer) {
				t.Fatal("image settings changed another container")
			}
		})
	}
}

func TestDaemonSetSecurityContext(t *testing.T) {
	testCases := []struct {
		name  string
		value *corev1.SecurityContext
	}{
		{
			name: "nil security context",
		},
		{
			name:  "with empty security context",
			value: &corev1.SecurityContext{},
		},
		{
			name: "with existing privileges",
			value: &corev1.SecurityContext{
				RunAsUser:                ptr.To[int64](1000),
				RunAsGroup:               ptr.To[int64](1000),
				Privileged:               ptr.To(true),
				AllowPrivilegeEscalation: ptr.To(true),
				Capabilities: &corev1.Capabilities{
					Add: []corev1.Capability{"SYS_ADMIN"},
				},
				SELinuxOptions:         &corev1.SELinuxOptions{Type: "rte_t"},
				ReadOnlyRootFilesystem: ptr.To(true),
			},
		},
		{
			name: "with hardened security context",
			value: &corev1.SecurityContext{
				RunAsUser:                ptr.To[int64](0),
				RunAsGroup:               ptr.To[int64](0),
				Privileged:               ptr.To(false),
				AllowPrivilegeEscalation: ptr.To(false),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ds := testDs.DeepCopy()
			containers := ds.Spec.Template.Spec.Containers
			containers[0], containers[1] = containers[1], containers[0]
			cnt := &containers[1]
			cnt.SecurityContext = tc.value.DeepCopy()
			want := ds.DeepCopy()
			wantSC := cnt.SecurityContext.DeepCopy()
			if wantSC == nil {
				wantSC = &corev1.SecurityContext{}
			}
			// intentionally ignore fields we don't set (e.g selinux options)
			wantSC.RunAsUser = ptr.To[int64](0)
			wantSC.RunAsGroup = ptr.To[int64](0)
			wantSC.Privileged = ptr.To(false)
			wantSC.AllowPrivilegeEscalation = ptr.To(false)
			wantSC.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
			want.Spec.Template.Spec.Containers[1].SecurityContext = wantSC

			if err := DaemonSetSecurityContext(ds); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(cnt.SecurityContext, wantSC); diff != "" {
				t.Fatalf("unexpected security context: diff=%s", diff)
			}
			if diff := cmp.Diff(ds, want); diff != "" {
				t.Fatalf("security context settings changed unrelated daemonset fields: %s", diff)
			}
			if err := DaemonSetSecurityContext(ds); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(ds, want); diff != "" {
				t.Fatalf("security context settings are not idempotent: %s", diff)
			}
		})
	}
}

func TestDaemonSetSecurityContextMissingContainer(t *testing.T) {
	testCases := []struct {
		name       string
		containers []corev1.Container
	}{
		{name: "without containers"},
		{
			name:       "without exporter container",
			containers: testDs.DeepCopy().Spec.Template.Spec.Containers[1:],
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ds := testDs.DeepCopy()
			ds.Spec.Template.Spec.Containers = tc.containers
			want := ds.DeepCopy()

			err := DaemonSetSecurityContext(ds)
			if err == nil {
				t.Fatal("expected an error for missing exporter container")
			}
			if !reflect.DeepEqual(ds, want) {
				t.Fatal("security context settings changed daemonset on error")
			}
		})
	}
}

func TestDaemonSetVolumeMountsAccess(t *testing.T) {
	testCases := []struct {
		name           string
		mounts         []corev1.VolumeMount
		expectedMounts []corev1.VolumeMount
	}{
		{
			name: "nil volume mounts",
		},
		{
			name:           "empty volume mounts",
			mounts:         []corev1.VolumeMount{},
			expectedMounts: []corev1.VolumeMount{},
		},
		{
			name: "writable host mounts",
			mounts: []corev1.VolumeMount{
				{
					Name:      "host-sys",
					MountPath: "/host-sys",
					SubPath:   "sys",
				},
				{
					Name:             "host-podresources",
					MountPath:        "/host-podresources",
					MountPropagation: ptr.To(corev1.MountPropagationHostToContainer),
				},
			},
			expectedMounts: []corev1.VolumeMount{
				{
					Name:      "host-sys",
					MountPath: "/host-sys",
					SubPath:   "sys",
					ReadOnly:  true,
				},
				{
					Name:             "host-podresources",
					MountPath:        "/host-podresources",
					MountPropagation: ptr.To(corev1.MountPropagationHostToContainer),
					ReadOnly:         true,
				},
			},
		},
		{
			name: "read-only host mounts",
			mounts: []corev1.VolumeMount{
				{
					Name:      "host-sys",
					MountPath: "/host-sys",
					ReadOnly:  true,
				},
				{
					Name:      "host-podresources",
					MountPath: "/host-podresources",
					ReadOnly:  true,
				},
			},
			expectedMounts: []corev1.VolumeMount{
				{
					Name:      "host-sys",
					MountPath: "/host-sys",
					ReadOnly:  true,
				},
				{
					Name:      "host-podresources",
					MountPath: "/host-podresources",
					ReadOnly:  true,
				},
			},
		},
		{
			name: "unrelated mounts",
			mounts: []corev1.VolumeMount{
				{
					Name:      "run-pfpstatus",
					MountPath: "/run/pfpstatus",
				},
				{
					Name:      "config",
					MountPath: "/config",
					ReadOnly:  true,
				},
				{
					Name:      "host-sys-extra",
					MountPath: "/host-sys",
				},
				{
					Name:      "other-host-podresources",
					MountPath: "/host-podresources",
				},
			},
			expectedMounts: []corev1.VolumeMount{
				{
					Name:      "run-pfpstatus",
					MountPath: "/run/pfpstatus",
				},
				{
					Name:      "config",
					MountPath: "/config",
					ReadOnly:  true,
				},
				{
					Name:      "host-sys-extra",
					MountPath: "/host-sys",
				},
				{
					Name:      "other-host-podresources",
					MountPath: "/host-podresources",
				},
			},
		},
		{
			name: "mixed mounts with repeated host volume",
			mounts: []corev1.VolumeMount{
				{
					Name:      "config",
					MountPath: "/config",
					ReadOnly:  true,
				},
				{
					Name:      "host-sys",
					MountPath: "/host-sys",
					ReadOnly:  true,
				},
				{
					Name:      "run-pfpstatus",
					MountPath: "/run/pfpstatus",
				},
				{
					Name:      "host-podresources",
					MountPath: "/host-podresources",
				},
				{
					Name:      "host-sys",
					MountPath: "/other-sys",
				},
			},
			expectedMounts: []corev1.VolumeMount{
				{
					Name:      "config",
					MountPath: "/config",
					ReadOnly:  true,
				},
				{
					Name:      "host-sys",
					MountPath: "/host-sys",
					ReadOnly:  true,
				},
				{
					Name:      "run-pfpstatus",
					MountPath: "/run/pfpstatus",
				},
				{
					Name:      "host-podresources",
					MountPath: "/host-podresources",
					ReadOnly:  true,
				},
				{
					Name:      "host-sys",
					MountPath: "/other-sys",
					ReadOnly:  true,
				},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ds := testDs.DeepCopy()
			containers := ds.Spec.Template.Spec.Containers
			// mix up container ordering (don't assume container[0] is the right one)
			containers[0], containers[1] = containers[1], containers[0]
			containers[0].VolumeMounts = []corev1.VolumeMount{
				{
					Name:      "host-sys",
					MountPath: "/host-sys",
				},
				{
					Name:      "host-podresources",
					MountPath: "/host-podresources",
				},
			}
			cnt := &containers[1]
			cnt.VolumeMounts = tc.mounts
			want := ds.DeepCopy()
			want.Spec.Template.Spec.Containers[1].VolumeMounts = tc.expectedMounts

			if err := DaemonSetVolumeMountsAccess(ds); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.expectedMounts, cnt.VolumeMounts); diff != "" {
				t.Fatalf("unexpected volume mounts: diff=%s", diff)
			}
			if diff := cmp.Diff(want, ds); diff != "" {
				t.Fatalf("volume mount access settings changed unrelated daemonset fields: %s", diff)
			}
			if err := DaemonSetVolumeMountsAccess(ds); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, ds); diff != "" {
				t.Fatalf("volume mount access settings are not idempotent: %s", diff)
			}
		})
	}
}

func TestDaemonSetVolumeMountsAccessMissingContainer(t *testing.T) {
	testCases := []struct {
		name       string
		containers []corev1.Container
	}{
		{
			name: "without containers",
		},
		{
			name: "without exporter container",
			containers: []corev1.Container{
				{
					Name: HelperContainerName,
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "host-sys",
							MountPath: "/host-sys",
						},
						{
							Name:      "host-podresources",
							MountPath: "/host-podresources",
						},
					},
				},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ds := testDs.DeepCopy()
			ds.Spec.Template.Spec.Containers = tc.containers
			want := ds.DeepCopy()

			err := DaemonSetVolumeMountsAccess(ds)
			if err == nil {
				t.Fatal("expected an error for missing exporter container")
			}
			if diff := cmp.Diff(want, ds); diff != "" {
				t.Fatalf("volume mount access settings changed daemonset on error: %s", diff)
			}
		})
	}
}

func TestUpdateDaemonSetArgs(t *testing.T) {
	type testCase struct {
		name         string
		conf         nropv1.NodeGroupConfig
		metricsTLS   objtls.Settings
		expectedArgs []string
	}

	pfpEnabled := nropv1.PodsFingerprintingEnabled
	pfpDisabled := nropv1.PodsFingerprintingDisabled

	refreshEvents := nropv1.InfoRefreshEvents
	refreshPeriodic := nropv1.InfoRefreshPeriodic

	infoRefreshPauseEnabled := nropv1.InfoRefreshPauseEnabled
	infoRefreshPauseDisabled := nropv1.InfoRefreshPauseDisabled

	testCases := []testCase{
		{
			name: "defaults",
			conf: nropv1.DefaultNodeGroupConfig(),
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name:       "cluster TLS profile on metrics",
			conf:       nropv1.DefaultNodeGroupConfig(),
			metricsTLS: objtls.NewSettings(&tls.Config{MinVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}}),
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
				"--metrics-tls-min-version=VersionTLS12", "--metrics-tls-cipher-suites=TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			},
		},
		{
			name: "override interval",
			conf: nropv1.NodeGroupConfig{
				InfoRefreshPeriod: &metav1.Duration{
					Duration: 32 * time.Second,
				},
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=32s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name: "explicitly disable restricted fingerprint",
			conf: nropv1.NodeGroupConfig{
				PodsFingerprinting: &pfpEnabled,
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=all", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name: "disable fingerprint",
			conf: nropv1.NodeGroupConfig{
				PodsFingerprinting: &pfpDisabled,
			},
			expectedArgs: []string{
				"--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name: "disable periodic update",
			conf: nropv1.NodeGroupConfig{
				InfoRefreshMode: &refreshEvents,
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--notify-file=/run/rte/notify", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name: "disable events for update",
			conf: nropv1.NodeGroupConfig{
				InfoRefreshMode: &refreshPeriodic,
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name: "disable publishing NRT data",
			conf: nropv1.NodeGroupConfig{
				InfoRefreshPause: &infoRefreshPauseEnabled,
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--no-publish", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name: "precisely enable publishing NRT data",
			conf: nropv1.NodeGroupConfig{
				InfoRefreshPause: &infoRefreshPauseDisabled,
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
		{
			name: "disable container NUMA placement reporting",
			conf: nropv1.NodeGroupConfig{
				NUMAPlacement: ptr.To(nropv1.NUMAPlacementNone),
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=none",
			},
		},
		{
			name: "precisely enable container NUMA placement reporting",
			conf: nropv1.NodeGroupConfig{
				NUMAPlacement: ptr.To(nropv1.NUMAPlacementContainer),
			},
			expectedArgs: []string{
				"--pods-fingerprint", "--pods-fingerprint-method=with-exclusive-resources", "--refresh-node-resources", "--add-nrt-owner=false", "--sleep-interval=10s", "--metrics-mode=httptls", "--numa-placement=container",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			origDs := testDs.DeepCopy()
			ds := testDs.DeepCopy()

			err := DaemonSetArgs(ds, tc.conf, tc.metricsTLS)
			if err != nil {
				t.Fatalf("update failed: %v", err)
			}

			expectCommandLine(t, ds, origDs, tc.name, tc.expectedArgs)
		})
	}
}

func TestUpdateDaemonSetTolerations(t *testing.T) {
	type testCase struct {
		name         string
		conf         nropv1.NodeGroupConfig
		existingTols []corev1.Toleration
		expectedTols []corev1.Toleration
	}

	testCases := []testCase{
		{
			name:         "defaults",
			conf:         nropv1.NodeGroupConfig{},
			expectedTols: []corev1.Toleration{},
		},
		{
			name: "add tolerations",
			conf: nropv1.NodeGroupConfig{
				Tolerations: []corev1.Toleration{
					{
						Key:    "foo",
						Value:  "1",
						Effect: corev1.TaintEffectNoSchedule,
					},
					{
						Key:    "bar",
						Value:  "A",
						Effect: corev1.TaintEffectNoSchedule,
					},
				},
			},
			expectedTols: []corev1.Toleration{
				{
					Key:    "foo",
					Value:  "1",
					Effect: corev1.TaintEffectNoSchedule,
				},
				{
					Key:    "bar",
					Value:  "A",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
		},
		{
			name: "overrides existing tolerations",
			conf: nropv1.NodeGroupConfig{
				Tolerations: []corev1.Toleration{
					{
						Key:    "bar",
						Value:  "A",
						Effect: corev1.TaintEffectNoSchedule,
					},
				},
			},
			existingTols: []corev1.Toleration{
				{
					Key:    "foo",
					Value:  "1",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
			expectedTols: []corev1.Toleration{
				{
					Key:    "bar",
					Value:  "A",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
		},
		{
			name: "conflicting with existing tolerations",
			conf: nropv1.NodeGroupConfig{
				Tolerations: []corev1.Toleration{
					{
						Key:    "foo",
						Value:  "42",
						Effect: corev1.TaintEffectNoSchedule,
					},
				},
			},
			existingTols: []corev1.Toleration{
				{
					Key:    "foo",
					Value:  "1",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
			expectedTols: []corev1.Toleration{
				{
					Key:    "foo",
					Value:  "42",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			origDs := testDs.DeepCopy()
			origDs.Spec.Template.Spec.Tolerations = nropv1.CloneTolerations(tc.existingTols)
			ds := origDs.DeepCopy()

			DaemonSetTolerations(ds, tc.conf.Tolerations)
			if !reflect.DeepEqual(ds.Spec.Template.Spec.Tolerations, tc.expectedTols) {
				t.Fatalf("update failed: expected=%v got=%v", tc.expectedTols, ds.Spec.Template.Spec.Tolerations)
			}
		})
	}
}

func expectCommandLine(t *testing.T, ds, origDs *appsv1.DaemonSet, testName string, expectedArgs []string) {
	expectedArgs = append(expectedArgs, commonArgs...)
	actualArgsSet := getSetFromStringList(ds.Spec.Template.Spec.Containers[0].Args)

	if len(actualArgsSet) != len(ds.Spec.Template.Spec.Containers[0].Args) {
		t.Errorf("ds RTE container arguments has duplicates; ds args \"%v\"", ds.Spec.Template.Spec.Containers[0].Args)
	}

	if len(expectedArgs) != len(ds.Spec.Template.Spec.Containers[0].Args) {
		t.Errorf("ds RTE container arguments does not match the expected; ds args \"%v\" vs expected args \"%v\"", ds.Spec.Template.Spec.Containers[0].Args, expectedArgs)
	}
	for _, arg := range expectedArgs {
		if idx := sliceIndex(ds.Spec.Template.Spec.Containers[0].Args, arg); idx == -1 {
			t.Errorf("%s: %s option missing from %v", testName, arg, ds.Spec.Template.Spec.Containers[0].Args)
		}
	}

	if !reflect.DeepEqual(origDs.Spec.Template.Spec.Containers[0].Command, ds.Spec.Template.Spec.Containers[0].Command) {
		t.Errorf("%s: unexpected change on command: %v", testName, ds.Spec.Template.Spec.Containers[0].Command)
	}

	if !reflect.DeepEqual(origDs.Spec.Template.Spec.Containers[1].Args, ds.Spec.Template.Spec.Containers[1].Args) {
		t.Errorf("%s: unexpected change on command: %v", testName, ds.Spec.Template.Spec.Containers[1].Args)
	}
	if !reflect.DeepEqual(origDs.Spec.Template.Spec.Containers[1].Command, ds.Spec.Template.Spec.Containers[1].Command) {
		t.Errorf("%s: unexpected change on command: %v", testName, ds.Spec.Template.Spec.Containers[1].Command)
	}
}

func sliceIndex(sl []string, s string) int {
	for idx, it := range sl {
		if it == s {
			return idx
		}
	}
	return -1
}
func getSetFromStringList(args []string) map[string]struct{} {
	argsSet := map[string]struct{}{}
	for _, arg := range args {
		keyVal := strings.Split(arg, "=")
		if len(keyVal) == 1 {
			argsSet[keyVal[0]] = struct{}{}
			continue
		}
		argsSet[keyVal[0]] = struct{}{}
	}
	return argsSet
}

func TestDaemonSetAffinitySettings(t *testing.T) {
	tests := []struct {
		name        string
		ds          *appsv1.DaemonSet
		labels      map[string]string
		expectedErr error
	}{
		{
			name: "no labels",
			ds: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "ds1",
				},
			},
			expectedErr: fmt.Errorf("no labels provided for PodAffinity"),
		},
		{
			name: "override affinity",
			ds: &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "ds1",
				},
				Spec: appsv1.DaemonSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Affinity: &corev1.Affinity{
								PodAntiAffinity: &corev1.PodAntiAffinity{
									RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
										{
											LabelSelector: &metav1.LabelSelector{
												MatchLabels: map[string]string{
													"test1": "test1",
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			labels: map[string]string{
				"test2": "test2",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dsCopy := tt.ds.DeepCopy()

			expectedAffinity := &corev1.Affinity{
				PodAntiAffinity: &corev1.PodAntiAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
						{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: tt.labels,
							},
							TopologyKey: "kubernetes.io/hostname",
						},
					},
				},
			}

			err := DaemonSetAffinitySettings(tt.ds, tt.labels)

			if err == nil && tt.expectedErr != nil {
				t.Fatalf("expected error %v but received nil", tt.expectedErr)
			}

			if err != nil && tt.expectedErr == nil {
				t.Fatalf("unexpected error %v", tt.expectedErr)
			}

			if tt.expectedErr != nil {
				expectedAffinity = dsCopy.Spec.Template.Spec.Affinity
				if err.Error() != tt.expectedErr.Error() {
					t.Fatalf("mismatching errors: expected %v got %v", tt.expectedErr, err)
				}
			}

			if !reflect.DeepEqual(expectedAffinity, tt.ds.Spec.Template.Spec.Affinity) {
				t.Errorf("expected affinity %+v, got %+v", expectedAffinity, tt.ds.Spec.Template.Spec.Affinity)
			}
		})
	}
}

func TestDaemonSetRolloutSettings(t *testing.T) {
	ds := testDs.DeepCopy()
	DaemonSetRolloutSettings(ds)

	if ds.Spec.UpdateStrategy.RollingUpdate == nil {
		t.Fatalf("missing rolling update settings")
	}
	if ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable == nil {
		t.Fatalf("missing rolling update max unavailable settings")
	}
	if err := checkPercIsAtLeast(ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable.String(), 10); err != nil {
		t.Fatalf("unexpected rolling update max unavailable setting: %v", err)
	}
}

func TestAllContainersTerminationMessagePolicy(t *testing.T) {
	ds := testDs.DeepCopy()
	AllContainersTerminationMessagePolicy(ds)

	for _, cnt := range ds.Spec.Template.Spec.Containers {
		if cnt.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
			t.Errorf("container %q termination message policy unexpectedly set to %q", cnt.Name, cnt.TerminationMessagePolicy)
		}
	}
}

func checkPercIsAtLeast(val string, amount int) error {
	if !strings.HasSuffix(val, "%") {
		return fmt.Errorf("not a percentage: %q", val)
	}
	val = strings.TrimSuffix(val, "%")
	perc, err := strconv.Atoi(val)
	if err != nil {
		return fmt.Errorf("not a percentage: %q: %w", val, err)
	}
	if perc < amount {
		return fmt.Errorf("percentage %q lower than the amount %v", perc, amount)
	}
	return nil
}
