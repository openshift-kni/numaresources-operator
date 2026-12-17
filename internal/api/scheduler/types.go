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

import "k8s.io/apimachinery/pkg/util/sets"

type ImageValidation struct {
	Enabled   bool
	Digests   sets.Set[string]
	Preferred string
}

type Digests struct {
	CurrentChannel      []string `json:"current_channel"`
	PreviousChannelLast string   `json:"prev_channel_last"`
	EUSChannelLast      string   `json:"eus_channel_last"`
}

func (ti *Digests) AddCurrentChannel(digest string) {
	ti.CurrentChannel = append(ti.CurrentChannel, digest)
}
