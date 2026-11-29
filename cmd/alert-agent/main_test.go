package main

import (
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/jcwearn/alert-agent/internal/controller"
)

func TestRunnerImageFromOwnPod(t *testing.T) {
	kube := fake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "alert-agent-abc", Namespace: "alert-agent"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "controller", Image: "ghcr.io/jcwearn/alert-agent:0.3.0@sha256:abc"},
		}},
	})
	t.Setenv("RUNNER_IMAGE", "")
	t.Setenv("POD_NAME", "alert-agent-abc")
	img, err := runnerImage(kube, "alert-agent")
	if err != nil || img != "ghcr.io/jcwearn/alert-agent:0.3.0@sha256:abc" {
		t.Fatalf("image = %q, err = %v", img, err)
	}

	t.Setenv("RUNNER_IMAGE", "override:1")
	if img, _ := runnerImage(kube, "alert-agent"); img != "override:1" {
		t.Errorf("RUNNER_IMAGE should win, got %q", img)
	}

	t.Setenv("RUNNER_IMAGE", "")
	t.Setenv("POD_NAME", "")
	if _, err := runnerImage(kube, "alert-agent"); err == nil {
		t.Error("no RUNNER_IMAGE and no POD_NAME should fail")
	}
}

// Missing UI auth config locks the UI rather than stopping the controller,
// so a bare image bump never takes triage down with it.
func TestUIAuthFailsClosed(t *testing.T) {
	cases := []struct {
		header, users, insecure string
		locked                  bool
	}{
		{"", "", "", true},
		{"X-Auth-Email", "", "", true},
		{"", "", "true", false},
		{"", "", "yes", true},
		{"X-Auth-Email", "a@example.com, b@example.com", "", false},
	}
	for _, c := range cases {
		t.Setenv("UI_AUTH_HEADER", c.header)
		t.Setenv("UI_ALLOWED_USERS", c.users)
		t.Setenv("UI_INSECURE_NO_AUTH", c.insecure)
		var opts controller.Options
		uiAuthFromEnv(&opts)
		if opts.UILocked != c.locked {
			t.Errorf("%+v: locked = %v", c, opts.UILocked)
		}
		if c.users != "" && len(opts.UIAllowedUsers) != 2 {
			t.Errorf("users = %q", opts.UIAllowedUsers)
		}
	}
}

func TestWebhookToken(t *testing.T) {
	t.Setenv("WEBHOOK_TOKEN_FILE", "")
	if tok, err := webhookToken(); err != nil || tok != "" {
		t.Errorf("unset: %q %v", tok, err)
	}
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBHOOK_TOKEN_FILE", p)
	if tok, err := webhookToken(); err != nil || tok != "s3cret" {
		t.Errorf("file: %q %v", tok, err)
	}
	if err := os.WriteFile(p, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := webhookToken(); err == nil {
		t.Error("an empty token file was accepted")
	}
	t.Setenv("WEBHOOK_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	if _, err := webhookToken(); err == nil {
		t.Error("a missing token file was accepted")
	}
}
