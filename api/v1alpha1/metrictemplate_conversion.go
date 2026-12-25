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

package v1alpha1

import (
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/conversion"

	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

// ConvertTo converts this v1alpha1 MetricTemplate (spoke) into the v1beta1 hub version.
// The v1alpha1 and v1beta1 schemas are identical, so the conversion is a lossless
// deep copy through JSON; the destination keeps its own apiVersion and kind.
func (src *MetricTemplate) ConvertTo(dstRaw conversion.Hub) error {
	dst, ok := dstRaw.(*rolloutv1beta1.MetricTemplate)
	if !ok {
		return fmt.Errorf("ConvertTo: expected *v1beta1.MetricTemplate, got %T", dstRaw)
	}
	return convertJSON(src, dst, rolloutv1beta1.GroupVersion.String(), "MetricTemplate")
}

// ConvertFrom converts the v1beta1 hub version into this v1alpha1 MetricTemplate (spoke).
func (dst *MetricTemplate) ConvertFrom(srcRaw conversion.Hub) error {
	src, ok := srcRaw.(*rolloutv1beta1.MetricTemplate)
	if !ok {
		return fmt.Errorf("ConvertFrom: expected *v1beta1.MetricTemplate, got %T", srcRaw)
	}
	return convertJSON(src, dst, GroupVersion.String(), "MetricTemplate")
}
