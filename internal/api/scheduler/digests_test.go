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
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"
)

func loadEmbeddedDigests() sets.Set[string] {
	var d Digests
	if err := json.Unmarshal([]byte(digestsData), &d); err != nil {
		panic(err)
	}
	digests := sets.New(d.CurrentChannel...)
	digests.Insert(d.PreviousChannelLast)
	if d.EUSChannelLast != "" {
		digests.Insert(d.EUSChannelLast)
	}
	return digests
}

func embeddedDigestsWith(extra ...string) sets.Set[string] {
	d := loadEmbeddedDigests().Clone()
	d.Insert(extra...)
	return d
}

func TestGetImageValidation(t *testing.T) {
	t.Setenv(CustomSchedulerDigestsEnvVar, "")
	embeddedDigests := loadEmbeddedDigests()
	type testCase struct {
		name     string
		envValue string
		expected ImageValidation
	}

	testCases := []testCase{
		{
			name: "validation enabled when env is empty",
			expected: ImageValidation{
				Enabled: true,
				Digests: embeddedDigests,
			},
		},
		{
			name:     "validation disabled when env is false",
			envValue: "false",
			expected: ImageValidation{
				Enabled: false,
				Digests: sets.New[string](),
			},
		},
		{
			name:     "validation enabled when env is true",
			envValue: "true",
			expected: ImageValidation{
				Enabled: true,
				Digests: embeddedDigests,
			},
		},
		{
			name:     "validation enabled for any value other than false",
			envValue: "anything",
			expected: ImageValidation{
				Enabled: true,
				Digests: embeddedDigests,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(SchedulerImageValidationEnvVar, tc.envValue)

			got, err := GetImageValidationData()
			if err != nil {
				t.Fatalf("Internal error: %v", err)
			}

			if !got.Enabled && got.Preferred != "" {
				t.Errorf("Preferred: got=%q want empty when validation is disabled", got.Preferred)
			}
			if got.Enabled != tc.expected.Enabled {
				t.Errorf("Enabled: got=%v want=%v", got.Enabled, tc.expected.Enabled)
			}
			if !got.Digests.Equal(tc.expected.Digests) {
				t.Errorf("Digests: got=%v want=%v", sets.List(got.Digests), sets.List(tc.expected.Digests))
			}
		})
	}
}

func TestGetImageValidationWithCustomDigests(t *testing.T) {
	const (
		customDigest1 = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		customDigest2 = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	)

	type testCase struct {
		name          string
		customDigests string
		validationEnv string
		expected      ImageValidation
	}

	testCases := []testCase{
		{
			name:          "extends embedded digests with a valid custom digest",
			customDigests: customDigest1,
			expected: ImageValidation{
				Enabled:   true,
				Digests:   embeddedDigestsWith(customDigest1),
				Preferred: customDigest1,
			},
		},
		{
			name:          "accepts multiple comma-separated custom digests",
			customDigests: customDigest1 + ", " + customDigest2,
			expected: ImageValidation{
				Enabled:   true,
				Digests:   embeddedDigestsWith(customDigest1, customDigest2),
				Preferred: customDigest2,
			},
		},
		{
			name:          "skips malformed custom digests",
			customDigests: "not-a-digest, sha256:short, " + customDigest1,
			expected: ImageValidation{
				Enabled:   true,
				Digests:   embeddedDigestsWith(customDigest1),
				Preferred: customDigest1,
			},
		},
		{
			name:          "prefers last valid digest despite trailing malformed and empty entries",
			customDigests: customDigest1 + ", " + customDigest2 + ", sha256:short, , ",
			expected: ImageValidation{
				Enabled:   true,
				Digests:   embeddedDigestsWith(customDigest1, customDigest2),
				Preferred: customDigest2,
			},
		},
		{
			name:          "validation disabled ignores custom digests",
			customDigests: customDigest1,
			validationEnv: "false",
			expected: ImageValidation{
				Enabled: false,
				Digests: sets.New[string](),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(SchedulerImageValidationEnvVar, tc.validationEnv)
			t.Setenv(CustomSchedulerDigestsEnvVar, tc.customDigests)

			got, err := GetImageValidationData()
			if err != nil {
				t.Fatalf("Internal error: %v", err)
			}

			if got.Preferred != tc.expected.Preferred {
				t.Errorf("Preferred: got=%q want=%q", got.Preferred, tc.expected.Preferred)
			}
			if got.Enabled != tc.expected.Enabled {
				t.Errorf("Enabled: got=%v want=%v", got.Enabled, tc.expected.Enabled)
			}
			if !got.Digests.Equal(tc.expected.Digests) {
				t.Errorf("Digests: got=%v want=%v", sets.List(got.Digests), sets.List(tc.expected.Digests))
			}
		})
	}
}

func TestParseCustomSchedulerDigests(t *testing.T) {
	const validDigest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	type testCase struct {
		name     string
		input    string
		expected []string
	}

	testCases := []testCase{
		{
			name:     "empty input",
			input:    "",
			expected: []string{},
		},
		{
			name:     "single valid digest",
			input:    validDigest,
			expected: []string{validDigest},
		},
		{
			name:     "trims whitespace and skips empty entries",
			input:    "  " + validDigest + " , , ",
			expected: []string{validDigest},
		},
		{
			name:     "skips malformed digests",
			input:    "not-a-digest, sha256:short",
			expected: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseCustomSchedulerDigests(tc.input)
			if len(got) != len(tc.expected) {
				t.Fatalf("got=%v want=%v", got, tc.expected)
			}
			for i := range got {
				if got[i] != tc.expected[i] {
					t.Errorf("index %d: got=%q want=%q", i, got[i], tc.expected[i])
				}
			}
		})
	}
}

func TestSelectPreferred(t *testing.T) {
	const (
		current1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		current2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		previous = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		eus      = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
		custom1  = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
		custom2  = "sha256:6666666666666666666666666666666666666666666666666666666666666666"
	)

	testCases := []struct {
		name        string
		digests     Digests
		userDigests []string
		expected    string
	}{
		{
			name: "last custom digest overrides embedded digests",
			digests: Digests{
				CurrentChannel:      []string{current1, current2},
				PreviousChannelLast: previous,
				EUSChannelLast:      eus,
			},
			userDigests: []string{custom1, custom2},
			expected:    custom2,
		},
		{
			name: "last current channel digest overrides EUS and previous channel",
			digests: Digests{
				CurrentChannel:      []string{current1, current2},
				PreviousChannelLast: previous,
				EUSChannelLast:      eus,
			},
			expected: current2,
		},
		{
			name: "EUS overrides previous channel when current channel is empty",
			digests: Digests{
				PreviousChannelLast: previous,
				EUSChannelLast:      eus,
			},
			expected: eus,
		},
		{
			name:     "previous channel is the final fallback",
			digests:  Digests{PreviousChannelLast: previous},
			expected: previous,
		},
		{
			name: "no digests yields no preference",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectPreferred(tc.digests, tc.userDigests); got != tc.expected {
				t.Errorf("Preferred: got=%q want=%q", got, tc.expected)
			}
		})
	}
}
