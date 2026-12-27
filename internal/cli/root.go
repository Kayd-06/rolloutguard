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

// Package cli implements the kubectl-rolloutguard plugin commands.
package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

// Build-time version variables set via -ldflags.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// Options holds shared CLI configuration and injectable dependencies for testing.
type Options struct {
	Kubeconfig    string
	Context       string
	Namespace     string
	Out           io.Writer
	ErrOut        io.Writer
	ClientFactory func(opts *Options) (client.Client, string, error)
}

func (o *Options) ensureDefaults() {
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.ErrOut == nil {
		o.ErrOut = os.Stderr
	}
	if o.ClientFactory == nil {
		o.ClientFactory = defaultClientFactory
	}
}

func (o *Options) clientAndNamespace() (client.Client, string, error) {
	o.ensureDefaults()
	return o.ClientFactory(o)
}

func defaultClientFactory(opts *Options) (client.Client, string, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if opts.Kubeconfig != "" {
		loadingRules.ExplicitPath = opts.Kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if opts.Context != "" {
		overrides.CurrentContext = opts.Context
	}
	if opts.Namespace != "" {
		overrides.Context.Namespace = opts.Namespace
	}

	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)
	restCfg, err := kubeConfig.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("load kubeconfig: %w", err)
	}

	ns, _, err := kubeConfig.Namespace()
	if err != nil || ns == "" {
		ns = "default"
	}
	if opts.Namespace != "" {
		ns = opts.Namespace
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, "", fmt.Errorf("register client-go scheme: %w", err)
	}
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		return nil, "", fmt.Errorf("register rolloutv1alpha1 scheme: %w", err)
	}
	if err := rolloutv1beta1.AddToScheme(scheme); err != nil {
		return nil, "", fmt.Errorf("register rolloutv1beta1 scheme: %w", err)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		return nil, "", fmt.Errorf("register gatewayv1 scheme: %w", err)
	}

	c, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, "", fmt.Errorf("create kubernetes client: %w", err)
	}
	return c, ns, nil
}

// NewRootCmd constructs the root cobra command for kubectl-rolloutguard.
func NewRootCmd(opts *Options) *cobra.Command {
	if opts == nil {
		opts = &Options{}
	}
	opts.ensureDefaults()

	root := &cobra.Command{
		Use:           "kubectl-rolloutguard",
		Short:         "Manage RolloutGuard progressive canary rollouts",
		Long:          "kubectl-rolloutguard inspects and controls CanaryRollout resources managed by the RolloutGuard operator.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(opts.Out)
	root.SetErr(opts.ErrOut)

	pf := root.PersistentFlags()
	pf.StringVar(&opts.Kubeconfig, "kubeconfig", opts.Kubeconfig, "Path to kubeconfig file")
	pf.StringVar(&opts.Context, "context", opts.Context, "Kubeconfig context name")
	pf.StringVarP(&opts.Namespace, "namespace", "n", opts.Namespace, "Kubernetes namespace")

	root.AddCommand(
		newListCmd(opts),
		newStatusCmd(opts),
		newHistoryCmd(opts),
		newWatchCmd(opts),
		newPauseCmd(opts),
		newResumeCmd(opts),
		newPromoteCmd(opts),
		newAbortCmd(opts),
		newUndoCmd(opts),
		newVersionCmd(opts),
	)
	return root
}
