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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/controller"
)

func newListCmd(opts *Options) *cobra.Command {
	var allNamespaces bool
	var outputFormat string

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List CanaryRollout resources",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateOutputFormat(outputFormat); err != nil {
				return err
			}
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}

			var list rolloutv1alpha1.CanaryRolloutList
			var listOpts []client.ListOption
			if !allNamespaces {
				listOpts = append(listOpts, client.InNamespace(ns))
			}
			if err := c.List(cmd.Context(), &list, listOpts...); err != nil {
				return fmt.Errorf("list CanaryRollouts: %w", err)
			}

			sort.Slice(list.Items, func(i, j int) bool {
				if list.Items[i].Namespace != list.Items[j].Namespace {
					return list.Items[i].Namespace < list.Items[j].Namespace
				}
				return list.Items[i].Name < list.Items[j].Name
			})

			return formatRolloutList(opts.Out, &list, outputFormat, time.Now())
		},
	}

	cmd.Flags().BoolVarP(&allNamespaces, "all-namespaces", "A", false, "List CanaryRollouts across all namespaces")
	cmd.Flags().StringVarP(&outputFormat, "output", "o", "table", "Output format: table, json, or yaml")
	return cmd
}

func newStatusCmd(opts *Options) *cobra.Command {
	var watch bool
	var interval time.Duration
	var exitOnComplete bool
	var outputFormat string
	var dashboard bool
	dash := &watchOptions{}

	cmd := &cobra.Command{
		Use:   "status <name>",
		Short: "Show detailed status of a CanaryRollout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateOutputFormat(outputFormat); err != nil {
				return err
			}
			if interval <= 0 {
				return fmt.Errorf("--interval must be greater than 0")
			}
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}

			key := types.NamespacedName{Namespace: ns, Name: args[0]}
			if dashboard {
				if outputFormat != "table" {
					return fmt.Errorf("--dashboard cannot be combined with -o %s", outputFormat)
				}
				dash.interval = interval
				dash.untilComplete = dash.untilComplete || exitOnComplete
				if err := dash.validate(); err != nil {
					return err
				}
				if !watch {
					// Render a single dashboard frame and exit.
					return renderDashboardOnce(cmd.Context(), c, key, opts.Out, *dash)
				}
				return runDashboard(cmd.Context(), c, key, opts.Out, *dash)
			}
			renderOnce := func(ctx context.Context) (*rolloutv1alpha1.CanaryRollout, error) {
				var cr rolloutv1alpha1.CanaryRollout
				if err := c.Get(ctx, key, &cr); err != nil {
					return nil, fmt.Errorf("get CanaryRollout %s: %w", key.String(), err)
				}
				if err := formatRolloutStatus(opts.Out, &cr, outputFormat); err != nil {
					return nil, err
				}
				return &cr, nil
			}

			cr, err := renderOnce(cmd.Context())
			if err != nil {
				return err
			}
			if !watch {
				return nil
			}
			if (exitOnComplete || dash.untilComplete) && isTerminalPhase(cr.Status.Phase) {
				return nil
			}

			lastSig := rolloutSignature(cr)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()

			for {
				select {
				case <-cmd.Context().Done():
					return nil
				case <-ticker.C:
					var next rolloutv1alpha1.CanaryRollout
					if err := c.Get(cmd.Context(), key, &next); err != nil {
						return fmt.Errorf("watch CanaryRollout %s: %w", key.String(), err)
					}
					sig := rolloutSignature(&next)
					if sig != lastSig {
						_, _ = fmt.Fprintln(opts.Out)
						if err := formatRolloutStatus(opts.Out, &next, outputFormat); err != nil {
							return err
						}
						lastSig = sig
					}
					if (exitOnComplete || dash.untilComplete) && isTerminalPhase(next.Status.Phase) {
						return nil
					}
				}
			}
		},
	}

	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "Watch for rollout status changes")
	cmd.Flags().DurationVar(&interval, "interval", 2*time.Second, "Polling interval when --watch is enabled")
	cmd.Flags().BoolVar(&exitOnComplete, "exit-on-complete", false, "Exit --watch once the rollout reaches Succeeded or Degraded")
	cmd.Flags().StringVarP(&outputFormat, "output", "o", "table", "Output format: table, json, or yaml")
	cmd.Flags().BoolVar(&dashboard, "dashboard", false, "Render the live terminal dashboard (with --watch, redraws in place until Ctrl+C)")
	cmd.Flags().BoolVar(&dash.color, "color", false, "Force ANSI colors in --dashboard output")
	cmd.Flags().BoolVar(&dash.plain, "plain", false, "Use plain ASCII without ANSI colors in --dashboard output")
	cmd.Flags().IntVar(&dash.maxEvents, "events", defaultDashboardEvent, "Maximum number of recent Kubernetes Events shown by --dashboard")
	cmd.Flags().BoolVar(&dash.untilComplete, "until-complete", false, "Alias for --exit-on-complete")
	return cmd
}

func newPauseCmd(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "pause <name>",
		Short: "Pause progression of an active CanaryRollout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}
			key := types.NamespacedName{Namespace: ns, Name: args[0]}
			err = mutateRolloutWithRetry(cmd.Context(), c, key, func(cr *rolloutv1alpha1.CanaryRollout) {
				cr.Spec.Paused = true
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(opts.Out, "CanaryRollout %s/%s paused\n", ns, args[0])
			return nil
		},
	}
}

func newResumeCmd(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "resume <name>",
		Short: "Resume a paused CanaryRollout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}
			key := types.NamespacedName{Namespace: ns, Name: args[0]}
			err = mutateRolloutWithRetry(cmd.Context(), c, key, func(cr *rolloutv1alpha1.CanaryRollout) {
				cr.Spec.Paused = false
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(opts.Out, "CanaryRollout %s/%s resumed\n", ns, args[0])
			return nil
		},
	}
}

func newPromoteCmd(opts *Options) *cobra.Command {
	var full bool

	cmd := &cobra.Command{
		Use:   "promote <name>",
		Short: "Manually promote a CanaryRollout to the next step or full promotion",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}
			mode := controller.PromoteModeStep
			if full {
				mode = controller.PromoteModeFull
			}
			key := types.NamespacedName{Namespace: ns, Name: args[0]}
			err = mutateRolloutWithRetry(cmd.Context(), c, key, func(cr *rolloutv1alpha1.CanaryRollout) {
				if cr.Annotations == nil {
					cr.Annotations = map[string]string{}
				}
				cr.Annotations[controller.PromoteAnnotation] = mode
				cr.Spec.Paused = false
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(opts.Out, "CanaryRollout %s/%s promoted (mode=%s)\n", ns, args[0], mode)
			return nil
		},
	}

	cmd.Flags().BoolVar(&full, "full", false, "Skip remaining steps and promote directly to 100%")
	return cmd
}

func newAbortCmd(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "abort <name>",
		Short: "Abort a CanaryRollout and trigger immediate rollback to stable",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}
			key := types.NamespacedName{Namespace: ns, Name: args[0]}
			err = mutateRolloutWithRetry(cmd.Context(), c, key, func(cr *rolloutv1alpha1.CanaryRollout) {
				// Clear Paused so abort passes the validating webhook even on a paused rollout.
				cr.Spec.Paused = false
				cr.Spec.Abort = true
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(opts.Out, "CanaryRollout %s/%s aborted\n", ns, args[0])
			return nil
		},
	}
}

func newVersionCmd(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print kubectl-rolloutguard CLI version",
		Args:  cobra.NoArgs,
		Run: func(_ *cobra.Command, _ []string) {
			_, _ = fmt.Fprintf(opts.Out, "kubectl-rolloutguard version %s (commit %s, built %s)\n", Version, Commit, Date)
		},
	}
}

func mutateRolloutWithRetry(
	ctx context.Context,
	c client.Client,
	key types.NamespacedName,
	mutate func(*rolloutv1alpha1.CanaryRollout),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cr rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, key, &cr); err != nil {
			return err
		}
		mutate(&cr)
		return c.Update(ctx, &cr)
	})
}

func validateOutputFormat(format string) error {
	switch format {
	case "table", "json", "yaml":
		return nil
	default:
		return fmt.Errorf("unsupported output format %q (expected table, json, or yaml)", format)
	}
}

func formatRolloutList(w io.Writer, list *rolloutv1alpha1.CanaryRolloutList, format string, now time.Time) error {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	case "yaml":
		raw, err := sigsyaml.Marshal(list)
		if err != nil {
			return err
		}
		_, err = w.Write(raw)
		return err
	case "table":
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "NAMESPACE\tNAME\tSTRATEGY\tPHASE\tWEIGHT\tSTEP\tTARGET\tCANARY IMAGE\tAGE")
		for i := range list.Items {
			cr := &list.Items[i]
			phase := string(cr.Status.Phase)
			if phase == "" {
				phase = "Pending"
			}
			stepStr := fmt.Sprintf("%d/%d", cr.Status.CurrentStepIndex, len(cr.Spec.Steps))
			if cr.Spec.BlueGreen != nil {
				stepStr = blueGreenStateLabel(cr, now)
			}
			age := formatAge(now.Sub(cr.CreationTimestamp.Time))
			if cr.CreationTimestamp.IsZero() {
				age = "<unknown>"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d%%\t%s\t%s\t%s\t%s\n",
				cr.Namespace,
				cr.Name,
				strategyName(cr),
				phase,
				cr.Status.CurrentWeight,
				stepStr,
				cr.Spec.TargetRef.Name,
				cr.Spec.CanaryImage,
				age,
			)
		}
		return tw.Flush()
	default:
		return validateOutputFormat(format)
	}
}

func formatRolloutStatus(w io.Writer, cr *rolloutv1alpha1.CanaryRollout, format string) error {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(cr)
	case "yaml":
		raw, err := sigsyaml.Marshal(cr)
		if err != nil {
			return err
		}
		_, err = w.Write(raw)
		return err
	case "table":
		phase := string(cr.Status.Phase)
		if phase == "" {
			phase = "Pending"
		}
		_, _ = fmt.Fprintf(w, "Name:          %s\n", cr.Name)
		_, _ = fmt.Fprintf(w, "Namespace:     %s\n", cr.Namespace)
		_, _ = fmt.Fprintf(w, "Strategy:      %s\n", strategyName(cr))
		_, _ = fmt.Fprintf(w, "Phase:         %s\n", phase)
		_, _ = fmt.Fprintf(w, "Progress:      %s %d%% (step %d/%d)\n",
			renderProgressBar(cr.Status.CurrentWeight, 20),
			cr.Status.CurrentWeight,
			cr.Status.CurrentStepIndex,
			len(cr.Spec.Steps),
		)
		_, _ = fmt.Fprintf(w, "Target:        Deployment/%s\n", cr.Spec.TargetRef.Name)
		_, _ = fmt.Fprintf(w, "Stable Image:  %s\n", emptyFallback(cr.Status.StableImage, "<pending>"))
		_, _ = fmt.Fprintf(w, "Canary Image:  %s\n", cr.Spec.CanaryImage)
		if cr.Spec.BlueGreen != nil {
			active, preview := blueGreenServiceNames(cr)
			_, _ = fmt.Fprintf(w, "Blue-Green:    %s\n", blueGreenStateLabel(cr, time.Now()))
			_, _ = fmt.Fprintf(w, "Live Traffic:  %s\n", blueGreenLiveRevision(cr))
			_, _ = fmt.Fprintf(w, "Services:      active=%s preview=%s\n", active, preview)
			if st := cr.Status.BlueGreen; st != nil {
				_, _ = fmt.Fprintf(w, "Preview Ready: %v\n", st.PreviewReady)
				if st.CutoverAt != nil {
					_, _ = fmt.Fprintf(w, "Cutover At:    %s\n", st.CutoverAt.UTC().Format(time.RFC3339))
				}
			}
		}
		_, _ = fmt.Fprintf(w, "Paused/Abort:  paused=%v abort=%v\n", cr.Spec.Paused, cr.Spec.Abort)
		if cr.Status.WaitingForApproval {
			_, _ = fmt.Fprintf(w, "Approval:      WAITING FOR APPROVAL (run: kubectl rolloutguard promote %s)\n", cr.Name)
		}
		_, _ = fmt.Fprintf(w, "Failed Checks: %d\n", cr.Status.FailedChecks)
		if cr.Status.LastAnalysisMessage != "" {
			_, _ = fmt.Fprintf(w, "Last Analysis: %s\n", cr.Status.LastAnalysisMessage)
		}
		if st := cr.Status.LastStatisticalAnalysis; st != nil {
			_, _ = fmt.Fprintf(w, "Statistical:   %s\n", formatStatisticalStatus(st))
		}
		if st := cr.Status.LastAnalysisScore; st != nil {
			_, _ = fmt.Fprintf(w, "Canary Score:  %s\n", formatScoreSummary(st))
			for _, m := range st.Metrics {
				_, _ = fmt.Fprintf(w, "  - %s\n", formatScoreMetric(m))
			}
		}
		if len(cr.Status.Conditions) > 0 {
			_, _ = fmt.Fprintln(w, "\nConditions:")
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "  TYPE\tSTATUS\tREASON\tMESSAGE")
			for _, cond := range cr.Status.Conditions {
				_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", cond.Type, cond.Status, cond.Reason, cond.Message)
			}
			return tw.Flush()
		}
		return nil
	default:
		return validateOutputFormat(format)
	}
}

func renderProgressBar(weight int32, width int) string {
	if weight < 0 {
		weight = 0
	}
	if weight > 100 {
		weight = 100
	}
	filled := int(weight) * width / 100
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}

func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func emptyFallback(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func isTerminalPhase(p rolloutv1alpha1.RolloutPhase) bool {
	return p == rolloutv1alpha1.PhaseSucceeded || p == rolloutv1alpha1.PhaseDegraded
}

func rolloutSignature(cr *rolloutv1alpha1.CanaryRollout) string {
	return fmt.Sprintf("%s|%d|%d|%d|%v|%v|%v|%s",
		cr.Status.Phase,
		cr.Status.CurrentWeight,
		cr.Status.CurrentStepIndex,
		cr.Status.FailedChecks,
		cr.Spec.Paused,
		cr.Spec.Abort,
		cr.Status.WaitingForApproval,
		cr.Status.LastAnalysisMessage,
	) + "|" + string(bgStateOf(cr))
}

// formatStatisticalStatus renders statistical canary analysis details, for example
// "latency (mannWhitneyU Fail): p=0.0012, effect=0.84, n=20/20".
func formatStatisticalStatus(st *rolloutv1alpha1.StatisticalAnalysisResult) string {
	prefix := st.Method
	if st.Template != "" {
		prefix = st.Template + " (" + st.Method
		if st.Verdict != "" {
			prefix += " " + st.Verdict
		}
		prefix += ")"
	} else if st.Verdict != "" {
		prefix += " " + st.Verdict
	}
	return fmt.Sprintf("%s: p=%s, effect=%s, n=%d/%d",
		prefix, emptyFallback(st.PValue, "n/a"), emptyFallback(st.EffectSize, "n/a"), st.BaselineSamples, st.CanarySamples)
}

func bgStateOf(cr *rolloutv1alpha1.CanaryRollout) rolloutv1alpha1.BlueGreenState {
	if cr.Status.BlueGreen == nil {
		return ""
	}
	return cr.Status.BlueGreen.State
}
