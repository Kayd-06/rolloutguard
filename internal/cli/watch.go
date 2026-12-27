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
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Kayd-06/rolloutguard/internal/traffic"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

// ANSI escape sequences used by the live dashboard.
const (
	ansiReset      = "\033[0m"
	ansiBold       = "\033[1m"
	ansiDim        = "\033[2m"
	ansiRed        = "\033[31m"
	ansiGreen      = "\033[32m"
	ansiYellow     = "\033[33m"
	ansiBlue       = "\033[34m"
	ansiMagenta    = "\033[35m"
	ansiCyan       = "\033[36m"
	ansiHideCursor = "\033[?25l"
	ansiShowCursor = "\033[?25h"
	ansiHome       = "\033[H"
	ansiClearDown  = "\033[J"
	ansiClearLine  = "\033[K"
)

const (
	dashboardBarWidth     = 20
	defaultDashboardEvent = 8
	maxEventMessageWidth  = 72
)

// watchOptions holds flags shared by `watch` and `status --watch --dashboard`.
type watchOptions struct {
	interval      time.Duration
	untilComplete bool
	color         bool
	plain         bool
	maxEvents     int
}

func (w *watchOptions) addFlags(cmd *cobra.Command, untilFlag, untilHelp string) {
	cmd.Flags().DurationVar(&w.interval, "interval", 2*time.Second, "Refresh interval for the live dashboard")
	cmd.Flags().BoolVar(&w.untilComplete, untilFlag, false, untilHelp)
	cmd.Flags().BoolVar(&w.color, "color", false, "Force ANSI colors even when output is not a terminal")
	cmd.Flags().BoolVar(&w.plain, "plain", false, "Disable ANSI colors, cursor control, and Unicode glyphs (plain ASCII)")
	cmd.Flags().IntVar(&w.maxEvents, "events", defaultDashboardEvent, "Maximum number of recent Kubernetes Events to show")
}

func newWatchCmd(opts *Options) *cobra.Command {
	w := &watchOptions{}
	cmd := &cobra.Command{
		Use:   "watch <name>",
		Short: "Watch a CanaryRollout on a live terminal dashboard",
		Long: "Watch renders a live dashboard for a CanaryRollout: phase, stable and canary images, " +
			"a traffic weight progress bar, analysis counters, and recent Kubernetes Events. " +
			"Press Ctrl+C to exit, or pass --until-complete to exit once the rollout reaches Succeeded or Degraded.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := w.validate(); err != nil {
				return err
			}
			c, ns, err := opts.clientAndNamespace()
			if err != nil {
				return err
			}
			key := types.NamespacedName{Namespace: ns, Name: args[0]}
			return runDashboard(cmd.Context(), c, key, opts.Out, *w)
		},
	}
	w.addFlags(cmd, "until-complete", "Exit once the rollout reaches Succeeded or Degraded")
	return cmd
}

func (w *watchOptions) validate() error {
	if w.color && w.plain {
		return fmt.Errorf("--color and --plain are mutually exclusive")
	}
	if w.interval <= 0 {
		return fmt.Errorf("--interval must be positive, got %s", w.interval)
	}
	if w.maxEvents < 0 {
		return fmt.Errorf("--events must be >= 0, got %d", w.maxEvents)
	}
	return nil
}

// renderStyle controls colors and glyphs for dashboard rendering.
type renderStyle struct {
	color bool
	plain bool
}

func (s renderStyle) paint(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return code + text + ansiReset
}

// writerIsTerminal reports whether w is a terminal file descriptor.
func writerIsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// resolveStyle decides color and glyph mode from flags and TTY detection.
func resolveStyle(w watchOptions, tty bool) renderStyle {
	if w.plain {
		return renderStyle{color: false, plain: true}
	}
	if w.color {
		return renderStyle{color: true}
	}
	if os.Getenv("NO_COLOR") != "" {
		return renderStyle{color: false, plain: !tty}
	}
	return renderStyle{color: tty, plain: !tty}
}

func phaseColor(p rolloutv1alpha1.RolloutPhase) string {
	switch p {
	case rolloutv1alpha1.PhaseSucceeded:
		return ansiGreen
	case rolloutv1alpha1.PhaseDegraded:
		return ansiRed
	case rolloutv1alpha1.PhaseRollingBack:
		return ansiMagenta
	case rolloutv1alpha1.PhaseAnalyzing:
		return ansiYellow
	case rolloutv1alpha1.PhasePromoting:
		return ansiCyan
	case rolloutv1alpha1.PhaseProgressing, rolloutv1alpha1.PhaseInitializing:
		return ansiBlue
	default:
		return ansiDim
	}
}

// renderPhaseBadge renders the phase as "[ PHASE ]", colored when enabled.
func renderPhaseBadge(p rolloutv1alpha1.RolloutPhase, s renderStyle) string {
	name := string(p)
	if name == "" {
		name = "Pending"
	}
	return s.paint(ansiBold+phaseColor(p), "[ "+strings.ToUpper(name)+" ]")
}

// renderWeightBar renders a fixed-width traffic weight bar.
// Unicode mode: [████████░░░░░░░░░░░░]; plain mode: [########------------].
func renderWeightBar(weight int32, width int, plain bool) string {
	if width <= 0 {
		width = dashboardBarWidth
	}
	if weight < 0 {
		weight = 0
	}
	if weight > 100 {
		weight = 100
	}
	filled := int(weight) * width / 100
	fill, empty := "█", "░"
	if plain {
		fill, empty = "#", "-"
	}
	return "[" + strings.Repeat(fill, filled) + strings.Repeat(empty, width-filled) + "]"
}

// dashboardEvent is a deduplicated Kubernetes Event row.
type dashboardEvent struct {
	Last    time.Time
	Type    string
	Reason  string
	Message string
	Count   int32
}

func eventTime(e *corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	default:
		return e.CreationTimestamp.Time
	}
}

func eventCount(e *corev1.Event) int32 {
	count := e.Count
	if e.Series != nil && e.Series.Count > count {
		count = e.Series.Count
	}
	if count < 1 {
		count = 1
	}
	return count
}

// selectRolloutEvents filters events for the given CanaryRollout, deduplicates
// repeated (type, reason, message) rows by keeping the newest and summing
// counts, sorts newest-first, and bounds the result to limit rows.
func selectRolloutEvents(events []corev1.Event, cr *rolloutv1alpha1.CanaryRollout, limit int) []dashboardEvent {
	type key struct{ typ, reason, msg string }
	merged := map[key]*dashboardEvent{}
	for i := range events {
		e := &events[i]
		ref := e.InvolvedObject
		if ref.Kind != "CanaryRollout" || ref.Name != cr.Name {
			continue
		}
		if ref.Namespace != "" && ref.Namespace != cr.Namespace {
			continue
		}
		if ref.UID != "" && cr.UID != "" && ref.UID != cr.UID {
			continue
		}
		k := key{e.Type, e.Reason, e.Message}
		ts := eventTime(e)
		if cur, ok := merged[k]; ok {
			cur.Count += eventCount(e)
			if ts.After(cur.Last) {
				cur.Last = ts
			}
			continue
		}
		merged[k] = &dashboardEvent{Last: ts, Type: e.Type, Reason: e.Reason, Message: e.Message, Count: eventCount(e)}
	}
	out := make([]dashboardEvent, 0, len(merged))
	for _, v := range merged {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Last.Equal(out[j].Last) {
			return out[i].Last.After(out[j].Last)
		}
		if out[i].Reason != out[j].Reason {
			return out[i].Reason < out[j].Reason
		}
		return out[i].Message < out[j].Message
	})
	if limit >= 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func truncateRunes(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 1 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

func analysisLimits(cr *rolloutv1alpha1.CanaryRollout) (failure, inconclusive string) {
	failure, inconclusive = "-", "-"
	if a := cr.Spec.Analysis; a != nil {
		if a.FailureLimit > 0 {
			failure = fmt.Sprintf("%d", a.FailureLimit)
		}
		if a.InconclusiveLimit > 0 {
			inconclusive = fmt.Sprintf("%d", a.InconclusiveLimit)
		}
	}
	return failure, inconclusive
}

// renderDashboard renders one dashboard frame.
func renderDashboard(cr *rolloutv1alpha1.CanaryRollout, events []dashboardEvent, s renderStyle, now time.Time, eventsErr error) string {
	var b strings.Builder
	sep := "─"
	if s.plain {
		sep = "-"
	}

	fmt.Fprintf(&b, "%s %s\n", s.paint(ansiBold, "RolloutGuard"), renderPhaseBadge(cr.Status.Phase, s))
	fmt.Fprintf(&b, "%s\n", strings.Repeat(sep, 64))
	fmt.Fprintf(&b, "Rollout:        %s\n", cr.Name)
	fmt.Fprintf(&b, "Namespace:      %s\n", cr.Namespace)
	fmt.Fprintf(&b, "Target:         Deployment/%s\n", cr.Spec.TargetRef.Name)
	fmt.Fprintf(&b, "Strategy:       %s\n", strategyName(cr))
	fmt.Fprintf(&b, "Stable Image:   %s\n", emptyFallback(cr.Status.StableImage, "<pending>"))
	fmt.Fprintf(&b, "Canary Image:   %s\n", cr.Spec.CanaryImage)

	flags := ""
	if cr.Spec.Paused {
		flags += " " + s.paint(ansiYellow, "[PAUSED]")
	}
	if cr.Status.WaitingForApproval {
		flags += " " + s.paint(ansiYellow, "[WAITING FOR APPROVAL]")
	}
	if cr.Spec.Abort {
		flags += " " + s.paint(ansiRed, "[ABORT]")
	}
	bar := renderWeightBar(cr.Status.CurrentWeight, dashboardBarWidth, s.plain)
	fmt.Fprintf(&b, "Canary Weight   %s %d%% (step %d/%d)%s\n",
		s.paint(ansiCyan, bar), cr.Status.CurrentWeight, cr.Status.CurrentStepIndex, len(cr.Spec.Steps), flags)
	if cr.Spec.TrafficRouting != nil && cr.Spec.TrafficRouting.HeaderRouting != nil {
		hr := cr.Spec.TrafficRouting.HeaderRouting
		matchType := hr.MatchType
		if matchType == "" {
			matchType = rolloutv1alpha1.HeaderMatchExact
		}
		fmt.Fprintf(&b, "Header Route:   %s=%s (%s)\n", hr.HeaderName, hr.HeaderValue, matchType)
	}
	if cr.Spec.TrafficRouting != nil && cr.Spec.TrafficRouting.Mirror != nil && cr.Spec.TrafficRouting.Mirror.Enabled {
		percent := int32(100)
		if p := cr.Spec.TrafficRouting.Mirror.Percent; p != nil {
			percent = *p
		}
		_, canarySvc := traffic.ResolveServiceNames(cr)
		fmt.Fprintf(&b, "Mirror:         %d%% of requests -> Service/%s\n", percent, canarySvc)
	}
	if cr.Status.WaitingForApproval {
		fmt.Fprintf(&b, "Manual Gate:    %s\n", s.paint(ansiYellow, fmt.Sprintf("Waiting for approval (run: kubectl rolloutguard promote %s)", cr.Name)))
	}
	if cr.Spec.BlueGreen != nil {
		active, preview := blueGreenServiceNames(cr)
		fmt.Fprintf(&b, "Blue-Green:     %s | live: %s\n", s.paint(ansiCyan, blueGreenStateLabel(cr, now)), blueGreenLiveRevision(cr))
		fmt.Fprintf(&b, "Services:       active=%s preview=%s\n", active, preview)
	}

	failureLimit, inconclusiveLimit := analysisLimits(cr)
	failed := fmt.Sprintf("%d/%s", cr.Status.FailedChecks, failureLimit)
	if cr.Status.FailedChecks > 0 {
		failed = s.paint(ansiRed, failed)
	}
	inconclusive := fmt.Sprintf("%d/%s", cr.Status.InconclusiveChecks, inconclusiveLimit)
	if cr.Status.InconclusiveChecks > 0 {
		inconclusive = s.paint(ansiYellow, inconclusive)
	}
	fmt.Fprintf(&b, "Analysis:       Failed: %s | Inconclusive: %s\n", failed, inconclusive)
	fmt.Fprintf(&b, "Last Analysis:  %s\n", emptyFallback(cr.Status.LastAnalysisMessage, "<none>"))
	if st := cr.Status.LastStatisticalAnalysis; st != nil {
		fmt.Fprintf(&b, "Statistical:    %s\n", formatStatisticalStatus(st))
	}
	if st := cr.Status.LastAnalysisScore; st != nil {
		score := formatScoreSummary(st)
		switch st.Verdict {
		case rolloutv1alpha1.ScoreVerdictPass:
			score = s.paint(ansiGreen, score)
		case rolloutv1alpha1.ScoreVerdictMarginal:
			score = s.paint(ansiYellow, score)
		case rolloutv1alpha1.ScoreVerdictFail:
			score = s.paint(ansiRed, score)
		}
		fmt.Fprintf(&b, "Canary Score:   %s\n", score)
		for _, m := range st.Metrics {
			fmt.Fprintf(&b, "  - %s\n", formatScoreMetric(m))
		}
	}

	fmt.Fprintf(&b, "\n%s\n", s.paint(ansiBold, "Recent Events"))
	switch {
	case eventsErr != nil:
		fmt.Fprintf(&b, "  <events unavailable: %s>\n", truncateRunes(eventsErr.Error(), maxEventMessageWidth))
	case len(events) == 0:
		fmt.Fprintf(&b, "  <no events>\n")
	default:
		// Pad columns manually: tabwriter counts ANSI escape bytes as visible width.
		reasonWidth := len("REASON")
		for _, e := range events {
			if n := utf8.RuneCountInString(e.Reason); n > reasonWidth {
				reasonWidth = n
			}
		}
		_, _ = fmt.Fprintf(&b, "  %-5s  %-7s  %-*s  %5s  %s\n", "AGE", "TYPE", reasonWidth, "REASON", "COUNT", "MESSAGE")
		for _, e := range events {
			age := formatAge(now.Sub(e.Last))
			if e.Last.IsZero() {
				age = "<unknown>"
			}
			typ := fmt.Sprintf("%-7s", e.Type)
			if e.Type == corev1.EventTypeWarning {
				typ = s.paint(ansiYellow, typ)
			}
			msg := truncateRunes(e.Message, maxEventMessageWidth)
			if s.plain {
				msg = strings.ReplaceAll(msg, "…", "...")
			}
			_, _ = fmt.Fprintf(&b, "  %-5s  %s  %-*s  %5d  %s\n", age, typ, reasonWidth, e.Reason, e.Count, msg)
		}
	}

	fmt.Fprintf(&b, "\n%s\n", s.paint(ansiDim, "Updated "+now.Format("15:04:05")+" | Ctrl+C to exit"))
	return b.String()
}

// fetchDashboardEvents lists namespace events and selects those for the rollout.
// A Forbidden error (missing events RBAC) is returned so the dashboard can show
// a notice instead of failing the whole watch.
func fetchDashboardEvents(ctx context.Context, c client.Client, cr *rolloutv1alpha1.CanaryRollout, limit int) ([]dashboardEvent, error) {
	if limit == 0 {
		return nil, nil
	}
	var list corev1.EventList
	if err := c.List(ctx, &list, client.InNamespace(cr.Namespace)); err != nil {
		return nil, err
	}
	return selectRolloutEvents(list.Items, cr, limit), nil
}

// runDashboard polls the rollout and redraws the dashboard until the context is
// cancelled (Ctrl+C), the rollout is deleted, or --until-complete is set and the
// rollout reaches a terminal phase.
func runDashboard(ctx context.Context, c client.Client, key types.NamespacedName, out io.Writer, w watchOptions) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()

	tty := writerIsTerminal(out)
	style := resolveStyle(w, tty)
	// Redraw in place only on a real terminal in non-plain mode.
	inPlace := tty && !w.plain

	if inPlace {
		_, _ = io.WriteString(out, ansiHideCursor)
		defer func() { _, _ = io.WriteString(out, ansiShowCursor) }()
	}

	var lastFrame string
	rendered := false
	for {
		var cr rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, key, &cr); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if rendered && apierrors.IsNotFound(err) {
				_, _ = fmt.Fprintf(out, "CanaryRollout %s deleted\n", key.String())
				return nil
			}
			return fmt.Errorf("get CanaryRollout %s: %w", key.String(), err)
		}

		events, eventsErr := fetchDashboardEvents(ctx, c, &cr, w.maxEvents)
		if ctx.Err() != nil {
			return nil
		}
		if eventsErr != nil && !apierrors.IsForbidden(eventsErr) {
			return fmt.Errorf("list events for CanaryRollout %s: %w", key.String(), eventsErr)
		}

		frame := renderDashboard(&cr, events, style, time.Now(), eventsErr)
		switch {
		case inPlace:
			var b strings.Builder
			b.WriteString(ansiHome)
			for _, line := range strings.SplitAfter(frame, "\n") {
				if line == "" {
					continue
				}
				b.WriteString(strings.TrimSuffix(line, "\n"))
				b.WriteString(ansiClearLine)
				if strings.HasSuffix(line, "\n") {
					b.WriteString("\n")
				}
			}
			b.WriteString(ansiClearDown)
			_, _ = io.WriteString(out, b.String())
		case !rendered || frameWithoutClock(frame) != frameWithoutClock(lastFrame):
			if rendered {
				_, _ = fmt.Fprintln(out)
			}
			_, _ = io.WriteString(out, frame)
		}
		lastFrame = frame
		rendered = true

		if w.untilComplete && isTerminalPhase(cr.Status.Phase) {
			return nil
		}

		timer := time.NewTimer(w.interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// frameWithoutClock strips the trailing "Updated ..." line so non-TTY output
// only reprints when something other than the clock changed.
func frameWithoutClock(frame string) string {
	idx := strings.LastIndex(frame, "Updated ")
	if idx < 0 {
		return frame
	}
	return frame[:idx]
}

// renderDashboardOnce renders a single dashboard frame (status --dashboard without --watch).
func renderDashboardOnce(ctx context.Context, c client.Client, key types.NamespacedName, out io.Writer, w watchOptions) error {
	var cr rolloutv1alpha1.CanaryRollout
	if err := c.Get(ctx, key, &cr); err != nil {
		return fmt.Errorf("get CanaryRollout %s: %w", key.String(), err)
	}
	events, eventsErr := fetchDashboardEvents(ctx, c, &cr, w.maxEvents)
	if eventsErr != nil && !apierrors.IsForbidden(eventsErr) {
		return fmt.Errorf("list events for CanaryRollout %s: %w", key.String(), eventsErr)
	}
	style := resolveStyle(w, writerIsTerminal(out))
	_, err := io.WriteString(out, renderDashboard(&cr, events, style, time.Now(), eventsErr))
	return err
}
