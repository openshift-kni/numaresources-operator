/*
Copyright 2021.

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

package status

import (
	"errors"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	nropv1 "github.com/openshift-kni/numaresources-operator/api/v1"
)

// TODO: are we duping these?
const (
	ConditionAvailable   = "Available"
	ConditionProgressing = "Progressing"
	ConditionDegraded    = "Degraded"
	ConditionUpgradeable = "Upgradeable"
)

const (
	// scheduler conditions
	ConditionDedicatedInformerActive = "DedicatedInformerActive"
)

const (
	// operator conditions
	ConditionMachineConfigPoolPaused = "MachineConfigPoolPaused"
)

// TODO: are we duping these?
const (
	ReasonAsExpected            = "AsExpected"
	ReasonInternalError         = "InternalError"
	ReasonCustomUserImage       = "CustomUserImage"
	ReasonInvalidSchedulerImage = "InvalidSchedulerImage"
)

const (
	ConditionTypeIncorrectNUMAResourcesOperatorResourceName = "IncorrectNUMAResourcesOperatorResourceName"
)

const (
	ConditionTypeIncorrectNUMAResourcesSchedulerResourceName = "IncorrectNUMAResourcesSchedulerResourceName"
)

func NUMAResourceOperatorNeedsUpdate(oldStatus, newStatus *nropv1.NUMAResourcesOperatorStatus) bool {
	os := oldStatus.DeepCopy()
	ns := newStatus.DeepCopy()

	resetIncomparableConditionFields(os.Conditions)
	resetIncomparableConditionFields(ns.Conditions)

	return !reflect.DeepEqual(os, ns)
}

func NUMAResourcesSchedulerNeedsUpdate(oldStatus, newStatus nropv1.NUMAResourcesSchedulerStatus) bool {
	os := oldStatus.DeepCopy()
	ns := newStatus.DeepCopy()

	resetIncomparableConditionFields(os.Conditions)
	resetIncomparableConditionFields(ns.Conditions)

	return !reflect.DeepEqual(os, ns)
}

func EqualConditions(current, updated []metav1.Condition) bool {
	c := CloneConditions(current)
	u := CloneConditions(updated)

	resetIncomparableConditionFields(c)
	resetIncomparableConditionFields(u)

	return reflect.DeepEqual(c, u)
}

// UpdateConditions compute new conditions based on arguments, and then compare with given current conditions.
// Returns the conditions to use, either current or newly computed, and a boolean flag which is `true` if conditions need
// update - so if they are updated since the current conditions.
func UpdateConditions(currentConditions []metav1.Condition, cond metav1.Condition, now time.Time) ([]metav1.Condition, bool) {
	conditions := NewConditions(cond, now)

	for _, cur := range currentConditions {
		if isBaseCondition(cur.Type) {
			continue
		}
		if FindCondition(conditions, cur.Type) == nil {
			conditions = append(conditions, cur)
		}
	}

	conds := CloneConditions(conditions)
	curConds := CloneConditions(currentConditions)

	resetIncomparableConditionFields(conds)
	resetIncomparableConditionFields(curConds)

	if reflect.DeepEqual(conds, curConds) {
		return currentConditions, false
	}
	return conditions, true
}

func isBaseCondition(t string) bool {
	return t == ConditionAvailable || t == ConditionUpgradeable || t == ConditionProgressing || t == ConditionDegraded
}

func FindCondition(conditions []metav1.Condition, condition string) *metav1.Condition {
	for idx := 0; idx < len(conditions); idx++ {
		cond := &conditions[idx]
		if cond.Type == condition {
			return cond
		}
	}
	return nil
}

func NewConditions(cond metav1.Condition, now time.Time) []metav1.Condition {
	conditions := newBaseConditions(now)
	switch cond.Type {
	case ConditionAvailable:
		conditions[0].Status = metav1.ConditionTrue
		conditions[0].ObservedGeneration = cond.ObservedGeneration
		conditions[1].Status = metav1.ConditionTrue
		conditions[1].ObservedGeneration = cond.ObservedGeneration
	case ConditionProgressing:
		conditions[2].Status = metav1.ConditionTrue
		conditions[2].Reason = cond.Reason
		conditions[2].Message = cond.Message
		conditions[2].ObservedGeneration = cond.ObservedGeneration
	case ConditionDegraded:
		conditions[3].Status = metav1.ConditionTrue
		conditions[3].Reason = cond.Reason
		conditions[3].Message = cond.Message
		conditions[3].ObservedGeneration = cond.ObservedGeneration
	}
	return conditions
}

func newBaseConditions(now time.Time) []metav1.Condition {
	return []metav1.Condition{
		{
			Type:               ConditionAvailable,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionAvailable,
		},
		{
			Type:               ConditionUpgradeable,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionUpgradeable,
		},
		{
			Type:               ConditionProgressing,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionProgressing,
		},
		{
			Type:               ConditionDegraded,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionDegraded,
		},
	}
}

func NewNUMAResourcesOperatorConditions() []metav1.Condition {
	now := time.Now()
	return append(newBaseConditions(now), operatorExtraConditions(now)...)
}

func EnsureNUMAResourcesOperatorConditions(conditions []metav1.Condition) []metav1.Condition {
	now := time.Now()
	for _, cond := range operatorExtraConditions(now) {
		if FindCondition(conditions, cond.Type) == nil {
			conditions = append(conditions, cond)
		}
	}
	return conditions
}

func operatorExtraConditions(now time.Time) []metav1.Condition {
	return []metav1.Condition{
		{
			Type:               ConditionMachineConfigPoolPaused,
			Status:             metav1.ConditionUnknown,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionMachineConfigPoolPaused,
		},
	}
}

func NewNUMAResourcesSchedulerBaseConditions() []metav1.Condition {
	now := time.Now()
	return []metav1.Condition{
		{
			Type:               ConditionAvailable,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionAvailable,
		},
		{
			Type:               ConditionUpgradeable,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionUpgradeable,
		},
		{
			Type:               ConditionProgressing,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionProgressing,
		},
		{
			Type:               ConditionDegraded,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionDegraded,
		},
		{
			Type:               ConditionDedicatedInformerActive,
			Status:             metav1.ConditionUnknown,
			LastTransitionTime: metav1.Time{Time: now},
			Reason:             ConditionDedicatedInformerActive,
		},
	}
}

func ReasonFromError(err error) string {
	if err == nil {
		return ReasonAsExpected
	}
	return ReasonInternalError
}

func MessageFromError(err error) string {
	if err == nil {
		return ""
	}
	unwErr := errors.Unwrap(err)
	if unwErr == nil {
		return err.Error()
	}
	return unwErr.Error()
}

func resetIncomparableConditionFields(conditions []metav1.Condition) {
	for idx := range conditions {
		conditions[idx].LastTransitionTime = metav1.Time{}
		conditions[idx].ObservedGeneration = 0
	}
}

func CloneConditions(conditions []metav1.Condition) []metav1.Condition {
	var c = make([]metav1.Condition, len(conditions))
	copy(c, conditions)
	return c
}

func GetUpdatedSchedulerConditions(conditions []metav1.Condition, condition metav1.Condition) []metav1.Condition {
	updatedConditions := NewNUMAResourcesSchedulerBaseConditions()
	if len(conditions) != 0 {
		updatedConditions = CloneConditions(conditions)
	}

	now := time.Now()
	for idx, cond := range updatedConditions {
		if cond.Type == condition.Type {
			updatedConditions[idx] = condition
			updatedConditions[idx].LastTransitionTime = metav1.Time{Time: now}
			break
		}
	}

	if condition.Type == ConditionAvailable {
		for idx, cond := range updatedConditions {
			if cond.Type == ConditionUpgradeable {
				updatedConditions[idx].Status = condition.Status
				updatedConditions[idx].LastTransitionTime = metav1.Time{Time: now}

				break
			}
		}
	}

	return updatedConditions
}
