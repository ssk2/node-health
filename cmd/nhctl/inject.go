package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/ssk2/node-health/pkg/profile/fake"
)

// kubectlOptions say how to reach the node-monitor pod on a node.
type kubectlOptions struct {
	Bin       string // the kubectl binary
	Context   string // --context, or the current one if empty
	Namespace string
	Selector  string // label selector of the node-monitor pods
	Container string
}

// Defaults match the Helm chart: the DaemonSet's pods and container are
// both called node-monitor.
const (
	defaultNamespace = "node-health"
	defaultSelector  = "app.kubernetes.io/name=node-monitor"
	defaultContainer = "node-monitor"
	monitorBinary    = "node-monitor"
)

// injection is a parsed `nhctl inject` command line.
type injection struct {
	Node    string
	Request fake.InjectRequest
	Kubectl kubectlOptions
}

// parseInject parses the arguments after `nhctl inject`.
func parseInject(args []string) (injection, error) {
	fs := flag.NewFlagSet("inject", flag.ContinueOnError)
	gpu := fs.Int("gpu", -1, "GPU index, 0..7")
	unset := fs.Bool("unset", false, "remove the fault instead of planting it (sdc, missing, component)")
	var k kubectlOptions
	fs.StringVar(&k.Bin, "kubectl", "kubectl", "kubectl binary")
	fs.StringVar(&k.Context, "context", "", "kubeconfig context")
	fs.StringVar(&k.Namespace, "namespace", defaultNamespace, "namespace node-monitor runs in")
	fs.StringVar(&k.Namespace, "n", defaultNamespace, "shorthand for --namespace")
	fs.StringVar(&k.Selector, "selector", defaultSelector, "label selector of the node-monitor pods")
	fs.StringVar(&k.Container, "container", defaultContainer, "container to exec in")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return injection{}, err
	}
	if len(pos) < 2 {
		return injection{}, usagef("inject needs a node and what to inject")
	}
	// The rest is the fake profile's own command line; let it parse and
	// validate, so nhctl and `node-monitor fake-inject` cannot disagree.
	rest := pos[1:]
	if *gpu >= 0 {
		rest = append(rest, "--gpu", strconv.Itoa(*gpu))
	}
	if *unset {
		rest = append(rest, "--unset")
	}
	req, err := fake.ParseInject(rest)
	if err != nil {
		return injection{}, usagef("%v", err)
	}
	if k.Namespace == "" || k.Selector == "" || k.Bin == "" {
		return injection{}, usagef("--kubectl, --namespace and --selector cannot be empty")
	}
	return injection{Node: pos[0], Request: req, Kubectl: k}, nil
}

// base is the kubectl command up to the verb.
func (k kubectlOptions) base() []string {
	argv := []string{k.Bin}
	if k.Context != "" {
		argv = append(argv, "--context", k.Context)
	}
	return append(argv, "--namespace", k.Namespace)
}

// findPodCommand lists the running node-monitor pods on a node, printing
// their names separated by spaces.
func findPodCommand(k kubectlOptions, node string) []string {
	return append(k.base(), "get", "pods",
		"--selector", k.Selector,
		"--field-selector", "spec.nodeName="+node+",status.phase=Running",
		"--output", "jsonpath={.items[*].metadata.name}")
}

// execCommand runs the injection in a node-monitor pod.
func execCommand(k kubectlOptions, pod string, req fake.InjectRequest) []string {
	argv := append(k.base(), "exec", pod)
	if k.Container != "" {
		argv = append(argv, "--container", k.Container)
	}
	argv = append(argv, "--", monitorBinary, fake.InjectSubcommand)
	return append(argv, req.Args()...)
}

func cmdInject(ctx context.Context, args []string, d deps) error {
	in, err := parseInject(args)
	if err != nil {
		return err
	}
	var out, errOut bytes.Buffer
	if err := d.run(ctx, findPodCommand(in.Kubectl, in.Node), &out, &errOut); err != nil {
		return fmt.Errorf("find the node-monitor pod on %s: %w: %s", in.Node, err, strings.TrimSpace(errOut.String()))
	}
	pods := strings.Fields(out.String())
	if len(pods) == 0 {
		return fmt.Errorf("no running node-monitor pod on node %q (namespace %s, selector %s)",
			in.Node, in.Kubectl.Namespace, in.Kubectl.Selector)
	}
	if err := d.run(ctx, execCommand(in.Kubectl, pods[0], in.Request), d.stdout, d.stderr); err != nil {
		return fmt.Errorf("inject on %s (pod %s): %w", in.Node, pods[0], err)
	}
	return nil
}
