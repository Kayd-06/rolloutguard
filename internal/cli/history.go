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
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	sigsyaml "sigs.k8s.io/yaml"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func newHistoryCmd(opts *Options) *cobra.Command {
	var outputFormat string

	cmd := &cobra.Command{
		Use:   "history <name>",
		Short: "Show the revision history of a CanaryRollout",
		Long:  "history lists the terminal rollout cycles (Completed, RolledBack, Aborted) recorded in a CanaryRollout's status.history.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateOutputFormat(outputFormat); err != nil {
				return err
			}
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}
			var cr rolloutv1alpha1.CanaryRollout
			if err := c.Get(cmd.Context(), types.NamespacedName{Namespace: ns, Name: args[0]}, &cr); err != nil {
				return fmt.Errorf("get CanaryRollout %s/%s: %w", ns, args[0], err)
			}
			return formatRolloutHistory(opts.Out, &cr, outputFormat)
		},
	}
	cmd.Flags().StringVarP(&outputFormat, "output", "o", "table", "Output format: table, json, or yaml")
	return cmd
}

func formatRolloutHistory(w io.Writer, cr *rolloutv1alpha1.CanaryRollout, format string) error {
	history := cr.Status.History
	switch format {
	case "json":
		if history == nil {
			history = []rolloutv1alpha1.RolloutHistoryEntry{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(history)
	case "yaml":
		if history == nil {
			history = []rolloutv1alpha1.RolloutHistoryEntry{}
		}
		out, err := sigsyaml.Marshal(history)
		if err != nil {
			return fmt.Errorf("marshal history yaml: %w", err)
		}
		_, err = w.Write(out)
		return err
	}

	if len(history) == 0 {
		_, err := fmt.Fprintf(w, "No rollout history recorded for %s yet.\n", cr.Name)
		return err
	}

	tw := tabwriter.NewWriter(w, 0, 4, 3, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REVISION\tOUTCOME\tIMAGE TRANSITION\tDURATION\tFINISHED\tREASON")
	for _, h := range history {
		prev := h.PreviousImage
		if prev == "" {
			prev = "<unknown>"
		}
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s -> %s\t%s\t%s\t%s\n",
			h.Revision, h.Outcome, prev, h.Image, historyDuration(h),
			h.FinishedAt.UTC().Format(time.RFC3339), h.Reason)
	}
	return tw.Flush()
}

func historyDuration(h rolloutv1alpha1.RolloutHistoryEntry) string {
	if h.StartedAt == nil || h.FinishedAt.IsZero() {
		return "<unknown>"
	}
	d := h.FinishedAt.Sub(h.StartedAt.Time)
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}
