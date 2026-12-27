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

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

// formatScoreSummary renders the aggregate weighted score, for example
// "85/100 MARGINAL (pass>=90, marginal>=60)".
func formatScoreSummary(st *rolloutv1alpha1.AnalysisScoreStatus) string {
	s := fmt.Sprintf("%s/100 %s (pass>=%d, marginal>=%d)",
		emptyFallback(st.Score, "n/a"), strings.ToUpper(string(st.Verdict)), st.PassScore, st.MarginalScore)
	if st.CriticalFailure {
		s += " [critical metric failed]"
	}
	return s
}

// formatScoreMetric renders one metric row of the weighted score breakdown.
func formatScoreMetric(m rolloutv1alpha1.MetricScoreStatus) string {
	s := fmt.Sprintf("%s: %s, weight=%d, contribution=%d", m.Name, m.Outcome, m.Weight, m.Contribution)
	if m.Critical {
		s += ", critical"
	}
	return s
}
