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
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

// undoTarget is the resolved rollback target of an undo command.
type undoTarget struct {
	image    string
	revision int64
	// source describes how the target was chosen.
	source string
}

func availableRevisions(history []rolloutv1alpha1.RolloutHistoryEntry) string {
	if len(history) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(history))
	for _, h := range history {
		parts = append(parts, fmt.Sprintf("%d (%s, %s)", h.Revision, h.Outcome, h.Image))
	}
	return strings.Join(parts, ", ")
}

// resolveUndoTarget selects the image to roll back to from status.history.
//
// With an explicit revision, the image recorded for that revision is used.
// Otherwise the most recent Completed revision whose image differs from the current
// spec.canaryImage is used, falling back to the latest history entry's previousImage.
func resolveUndoTarget(cr *rolloutv1alpha1.CanaryRollout, toRevision int64, explicit bool) (undoTarget, error) {
	history := cr.Status.History
	if len(history) == 0 {
		return undoTarget{}, fmt.Errorf("CanaryRollout %s/%s has no revision history to undo to", cr.Namespace, cr.Name)
	}
	current := cr.Spec.CanaryImage

	if explicit {
		for _, h := range history {
			if h.Revision != toRevision {
				continue
			}
			if h.Image == "" {
				return undoTarget{}, fmt.Errorf("revision %d of CanaryRollout %s/%s has no recorded image", toRevision, cr.Namespace, cr.Name)
			}
			if h.Image == current {
				return undoTarget{}, fmt.Errorf("revision %d already uses the current canary image %s; nothing to undo", toRevision, current)
			}
			return undoTarget{image: h.Image, revision: h.Revision, source: fmt.Sprintf("revision %d (%s)", h.Revision, h.Outcome)}, nil
		}
		return undoTarget{}, fmt.Errorf("revision %d not found in status.history of CanaryRollout %s/%s; available revisions: %s",
			toRevision, cr.Namespace, cr.Name, availableRevisions(history))
	}

	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if h.Outcome == rolloutv1alpha1.OutcomeCompleted && h.Image != "" && h.Image != current {
			return undoTarget{image: h.Image, revision: h.Revision, source: fmt.Sprintf("revision %d (Completed)", h.Revision)}, nil
		}
	}
	last := history[len(history)-1]
	if last.PreviousImage != "" && last.PreviousImage != current {
		return undoTarget{
			image:    last.PreviousImage,
			revision: last.Revision,
			source:   fmt.Sprintf("previousImage of revision %d", last.Revision),
		}, nil
	}
	return undoTarget{}, fmt.Errorf("no valid rollback target in status.history of CanaryRollout %s/%s for current image %s; available revisions: %s",
		cr.Namespace, cr.Name, current, availableRevisions(history))
}

func isTerminalRolloutPhase(p rolloutv1alpha1.RolloutPhase) bool {
	return p == rolloutv1alpha1.PhaseSucceeded || p == rolloutv1alpha1.PhaseDegraded
}

func newUndoCmd(opts *Options) *cobra.Command {
	var toRevision int64
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "undo <name> [--to-revision N] [--dry-run]",
		Short: "Roll a CanaryRollout back to a previous revision from status.history",
		Long: `undo sets spec.canaryImage to the image of a previous revision recorded in status.history,
so the controller rolls that image out again as a new rollout cycle.

Without --to-revision, undo picks the most recent Completed revision whose image differs from
the current spec.canaryImage, or the latest history entry's previousImage when no such revision exists.
The rollout must be in a terminal phase (Succeeded or Degraded); abort an active rollout first.
undo clears spec.paused and spec.abort so the restored revision can roll out.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}
			explicit := cmd.Flags().Changed("to-revision")
			if explicit && toRevision < 1 {
				return fmt.Errorf("--to-revision must be >= 1")
			}
			key := types.NamespacedName{Namespace: ns, Name: args[0]}

			var summary string
			err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var cr rolloutv1alpha1.CanaryRollout
				if err := c.Get(cmd.Context(), key, &cr); err != nil {
					return fmt.Errorf("get CanaryRollout %s: %w", key.String(), err)
				}
				if !isTerminalRolloutPhase(cr.Status.Phase) {
					phase := string(cr.Status.Phase)
					if phase == "" {
						phase = "Pending"
					}
					return fmt.Errorf("CanaryRollout %s is %s; undo requires a terminal phase (Succeeded or Degraded). "+
						"Run 'kubectl rolloutguard abort %s' first, then retry undo", key.String(), phase, cr.Name)
				}
				target, err := resolveUndoTarget(&cr, toRevision, explicit)
				if err != nil {
					return err
				}
				from := cr.Spec.CanaryImage
				var cleared []string
				if cr.Spec.Paused {
					cleared = append(cleared, "spec.paused")
				}
				if cr.Spec.Abort {
					cleared = append(cleared, "spec.abort")
				}
				note := ""
				if len(cleared) > 0 {
					note = "; cleared " + strings.Join(cleared, " and ")
				}
				if dryRun {
					summary = fmt.Sprintf("CanaryRollout %s/%s undo (dry run): would change canary image %s -> %s (target %s)%s",
						ns, cr.Name, from, target.image, target.source, note)
					return nil
				}
				cr.Spec.CanaryImage = target.image
				cr.Spec.Paused = false
				cr.Spec.Abort = false
				if err := c.Update(cmd.Context(), &cr); err != nil {
					return err
				}
				summary = fmt.Sprintf("CanaryRollout %s/%s undo: canary image %s -> %s (target %s)%s",
					ns, cr.Name, from, target.image, target.source, note)
				return nil
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(opts.Out, summary)
			return nil
		},
	}
	cmd.Flags().Int64Var(&toRevision, "to-revision", 0, "Revision number from status.history to roll back to (default: most recent previous Completed revision)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the planned rollback without modifying the cluster")
	return cmd
}
