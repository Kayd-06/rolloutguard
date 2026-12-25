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
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func i32(v int32) *int32 { return &v }

func baseRollout() *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "web"},
			CanaryImage: "web:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 50}, {SetWeight: 100}},
		},
	}
}

func TestDefault_NotificationsAndRevisionHistoryLimit(t *testing.T) {
	d := &CanaryRolloutCustomDefaulter{}

	cr := baseRollout()
	if err := d.Default(context.Background(), cr); err != nil {
		t.Fatalf("Default error: %v", err)
	}
	if cr.Spec.RevisionHistoryLimit == nil || *cr.Spec.RevisionHistoryLimit != 10 {
		t.Fatalf("expected revisionHistoryLimit default 10, got %v", cr.Spec.RevisionHistoryLimit)
	}

	cr = baseRollout()
	cr.Spec.RevisionHistoryLimit = i32(3)
	cr.Spec.Notifications = &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{
		{Name: "a", URL: "https://example.com/a"},
		{Name: "b", URL: "https://example.com/b", TimeoutSeconds: i32(12)},
	}}
	if err := d.Default(context.Background(), cr); err != nil {
		t.Fatalf("Default error: %v", err)
	}
	if *cr.Spec.RevisionHistoryLimit != 3 {
		t.Fatalf("explicit revisionHistoryLimit overwritten: %d", *cr.Spec.RevisionHistoryLimit)
	}
	if got := cr.Spec.Notifications.Webhooks[0].TimeoutSeconds; got == nil || *got != 5 {
		t.Fatalf("expected timeoutSeconds default 5, got %v", got)
	}
	if got := cr.Spec.Notifications.Webhooks[1].TimeoutSeconds; got == nil || *got != 12 {
		t.Fatalf("explicit timeoutSeconds overwritten: %v", got)
	}
}

func TestValidate_NotificationsAndRevisionHistoryLimit(t *testing.T) {
	v := &CanaryRolloutCustomValidator{}
	ctx := context.Background()

	valid := []struct {
		name   string
		mutate func(*rolloutv1alpha1.CanaryRollout)
	}{
		{"unset", func(*rolloutv1alpha1.CanaryRollout) {}},
		{"limit 1", func(cr *rolloutv1alpha1.CanaryRollout) { cr.Spec.RevisionHistoryLimit = i32(1) }},
		{"limit 50", func(cr *rolloutv1alpha1.CanaryRollout) { cr.Spec.RevisionHistoryLimit = i32(50) }},
		{"https and http urls", func(cr *rolloutv1alpha1.CanaryRollout) {
			cr.Spec.Notifications = &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{
				{Name: "a", URL: "https://hooks.example.com/rollout", TimeoutSeconds: i32(1),
					SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "s", Key: "k"},
					Events:    []rolloutv1alpha1.NotificationEvent{rolloutv1alpha1.EventRolloutCompleted, rolloutv1alpha1.EventRolloutAborted}},
				{Name: "b", URL: "http://127.0.0.1:8080/hook", TimeoutSeconds: i32(30)},
			}}
		}},
	}
	for _, tc := range valid {
		cr := baseRollout()
		tc.mutate(cr)
		if _, err := v.ValidateCreate(ctx, cr); err != nil {
			t.Errorf("%s: expected valid, got %v", tc.name, err)
		}
	}

	invalid := []struct {
		name    string
		want    string
		mutate  func(*rolloutv1alpha1.CanaryRollout)
		webhook []rolloutv1alpha1.WebhookNotificationSpec
	}{
		{name: "limit 0", want: "revisionHistoryLimit", mutate: func(cr *rolloutv1alpha1.CanaryRollout) { cr.Spec.RevisionHistoryLimit = i32(0) }},
		{name: "limit 51", want: "revisionHistoryLimit", mutate: func(cr *rolloutv1alpha1.CanaryRollout) { cr.Spec.RevisionHistoryLimit = i32(51) }},
		{name: "limit negative", want: "revisionHistoryLimit", mutate: func(cr *rolloutv1alpha1.CanaryRollout) { cr.Spec.RevisionHistoryLimit = i32(-1) }},
		{name: "empty name", want: "webhook name", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: " ", URL: "https://example.com"}}},
		{name: "duplicate name", want: "already used", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "https://example.com"}, {Name: "a", URL: "https://example.org"}}},
		{name: "empty url", want: "url", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: ""}}},
		{name: "ftp scheme", want: "http:// or https://", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "ftp://example.com/x"}}},
		{name: "no scheme", want: "http:// or https://", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "example.com/x"}}},
		{name: "empty host", want: "http:// or https://", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "https:///path"}}},
		{name: "bad event", want: "Unsupported value", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "https://example.com", Events: []rolloutv1alpha1.NotificationEvent{"RolloutExploded"}}}},
		{name: "secret empty name", want: "secretRef.name", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "https://example.com", SecretRef: &rolloutv1alpha1.WebhookSecretRef{Key: "k"}}}},
		{name: "secret empty key", want: "secretRef.key", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "https://example.com", SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "s"}}}},
		{name: "timeout 0", want: "timeoutSeconds", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "https://example.com", TimeoutSeconds: i32(0)}}},
		{name: "timeout 31", want: "timeoutSeconds", webhook: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "a", URL: "https://example.com", TimeoutSeconds: i32(31)}}},
	}
	for _, tc := range invalid {
		cr := baseRollout()
		if tc.mutate != nil {
			tc.mutate(cr)
		}
		if tc.webhook != nil {
			cr.Spec.Notifications = &rolloutv1alpha1.NotificationsSpec{Webhooks: tc.webhook}
		}
		_, err := v.ValidateCreate(ctx, cr)
		if err == nil {
			t.Errorf("%s: expected validation error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err.Error(), tc.want)
		}
		if _, err := v.ValidateUpdate(ctx, baseRollout(), cr); err == nil {
			t.Errorf("%s: expected validation error on update", tc.name)
		}
	}
}
