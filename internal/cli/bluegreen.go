/*
Copyright 2026 Kunal Dadlani.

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

package cli

import (
	"fmt"
	"time"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

const (
	strategyCanary    = "Canary"
	strategyBlueGreen = "BlueGreen"
)

// strategyName returns "BlueGreen" when spec.blueGreen is set, otherwise "Canary".
func strategyName(cr *rolloutv1alpha1.CanaryRollout) string {
	if cr.Spec.BlueGreen != nil {
		return strategyBlueGreen
	}
	return strategyCanary
}

func blueGreenServiceNames(cr *rolloutv1alpha1.CanaryRollout) (active, preview string) {
	active, preview = traffic.ResolveServiceNames(cr)
	if bg := cr.Spec.BlueGreen; bg != nil {
		if bg.ActiveService != "" {
			active = bg.ActiveService
		}
		if bg.PreviewService != "" {
			preview = bg.PreviewService
		}
	}
	return active, preview
}

// blueGreenStateLabel renders the human-readable Blue-Green state, including countdowns.
func blueGreenStateLabel(cr *rolloutv1alpha1.CanaryRollout, now time.Time) string {
	st := cr.Status.BlueGreen
	if st == nil || st.State == "" {
		if cr.Status.Phase == "" {
			return "Pending"
		}
		return string(cr.Status.Phase)
	}
	switch st.State {
	case rolloutv1alpha1.BlueGreenPreviewProvisioning:
		return "Preview Provisioning"
	case rolloutv1alpha1.BlueGreenPreviewReady:
		return "Preview Ready"
	case rolloutv1alpha1.BlueGreenPrePromotionAnalysis:
		return "Pre-Promotion Analysis"
	case rolloutv1alpha1.BlueGreenWaitingApproval:
		return "Waiting Approval"
	case rolloutv1alpha1.BlueGreenAutoPromotionDelay:
		label := "Auto-Promotion Delay"
		if bg := cr.Spec.BlueGreen; bg != nil && bg.AutoPromotionSeconds != nil && cr.Status.StepStartedAt != nil {
			remaining := cr.Status.StepStartedAt.Add(time.Duration(*bg.AutoPromotionSeconds) * time.Second).Sub(now)
			if remaining > 0 {
				label += fmt.Sprintf(" (%s left)", remaining.Round(time.Second))
			}
		}
		return label
	case rolloutv1alpha1.BlueGreenScaleDownDelay:
		label := "Cutover (Scale-Down Delay"
		if st.ScaleDownAt != nil {
			remaining := st.ScaleDownAt.Sub(now)
			if remaining < 0 {
				remaining = 0
			}
			label += fmt.Sprintf(" %s left", remaining.Round(time.Second))
		}
		return label + ")"
	case rolloutv1alpha1.BlueGreenFinalizing:
		return "Finalizing"
	case rolloutv1alpha1.BlueGreenCompleted:
		return "Completed"
	case rolloutv1alpha1.BlueGreenRolledBack:
		return "Rolled Back"
	default:
		return string(st.State)
	}
}

// blueGreenLiveRevision describes which revision currently receives live traffic.
func blueGreenLiveRevision(cr *rolloutv1alpha1.CanaryRollout) string {
	st := cr.Status.BlueGreen
	if st != nil && st.ActiveSelector == "green" && cr.Status.Phase != rolloutv1alpha1.PhaseDegraded {
		return "green (preview revision)"
	}
	return "blue (active revision)"
}
