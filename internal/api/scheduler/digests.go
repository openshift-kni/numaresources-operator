/*
 * Copyright 2026 Red Hat, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package scheduler

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"

	_ "embed"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
)

const (
	// CanonicalImageBaseName is the repository used when defaulting the scheduler image from a preferred digest.
	CanonicalImageBaseName = "registry.redhat.io/openshift5/noderesourcetopology-scheduler-rhel9"

	// SchedulerImageValidationEnvVar is the environment variable that controls whether the scheduler image validation is enabled.
	// If it is set to "false", the scheduler image validation is disabled; any other value is considered as enabled.
	SchedulerImageValidationEnvVar = "SCHEDULER_IMAGE_VALIDATION"

	// CustomSchedulerDigestsEnvVar is the environment variable that contains a user-provided comma-separated list of SHA256
	// digests of the scheduler images. It is used to extend the embedded digests.
	// With validation enabled, the last valid user-provided digest is preferred when the scheduler image is empty.
	CustomSchedulerDigestsEnvVar = "SCHEDULER_IMAGE_DIGESTS"
)

var (
	//go:embed _digests.json
	digestsData string

	// sha256DigestRE is a regular expression to match a sha256 digest at the end of a string as
	// per the OCI and docker registry specifications, e.g. it matches strings of exactly this shape:
	// sha256:a3f1b2c4d5e6...  (64 hex characters)
	sha256DigestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

func GetImageValidationData() (ImageValidation, error) {
	if os.Getenv(SchedulerImageValidationEnvVar) == "false" {
		return ImageValidation{
			Enabled: false,
			Digests: sets.New[string](),
		}, nil
	}

	digests, preferred, err := loadDigests()
	if err != nil {
		return ImageValidation{
			Enabled: false,
			Digests: sets.New[string](),
		}, err
	}
	return ImageValidation{
		Enabled:   true,
		Digests:   digests,
		Preferred: preferred,
	}, nil
}

func loadDigests() (sets.Set[string], string, error) {
	var d Digests
	if err := json.Unmarshal([]byte(digestsData), &d); err != nil {
		return nil, "", err
	}

	userDigests := getUserImageDigests()
	digests := sets.New(d.CurrentChannel...)
	digests.Insert(d.PreviousChannelLast)
	if d.EUSChannelLast != "" {
		digests.Insert(d.EUSChannelLast)
	}
	digests.Insert(userDigests...)
	preferred := selectPreferred(d, userDigests)

	klog.V(4).InfoS("trusted set of scheduler images",
		"preferred", preferred,
		"fromCurrentChannel", d.CurrentChannel,
		"latestFromPreviousChannel", d.PreviousChannelLast,
		"latestFromEUSChannel", d.EUSChannelLast,
		"customDigests", userDigests)

	return digests, preferred, nil
}

func selectPreferred(digests Digests, userDigests []string) string {
	if len(userDigests) > 0 {
		return userDigests[len(userDigests)-1]
	}
	if len(digests.CurrentChannel) > 0 {
		return digests.CurrentChannel[len(digests.CurrentChannel)-1]
	}
	if digests.EUSChannelLast != "" {
		return digests.EUSChannelLast
	}
	return digests.PreviousChannelLast
}

func IsValidDigest(digest string) bool {
	return sha256DigestRE.MatchString(digest)
}

func getUserImageDigests() []string {
	val := os.Getenv(CustomSchedulerDigestsEnvVar)
	if val == "" {
		return []string{}
	}
	return parseCustomSchedulerDigests(val)
}

func parseCustomSchedulerDigests(customList string) []string {
	ret := []string{}
	digests := strings.Split(strings.TrimSpace(customList), ",")
	for _, d := range digests {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if !sha256DigestRE.MatchString(d) {
			klog.Warningf("custom scheduler image digest %q is malformed: expected sha256:<64 hex chars>", d)
			continue
		}
		ret = append(ret, d)
	}

	return ret
}
