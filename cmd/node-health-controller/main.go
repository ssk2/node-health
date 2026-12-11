// Command node-health-controller: state machine, escalation ladder, fleet
// brake, repair actions and CSP client. The only writer of machine state,
// taints and labels. The logic is in pkg/controller; this is wiring.
// See docs/DESIGN.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ssk2/node-health/internal/stub"
	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/controller"
	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/csp/mock"
	_ "github.com/ssk2/node-health/pkg/profile/all"
	"github.com/ssk2/node-health/pkg/store/storeopen"
)

const name = "node-health-controller"

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	addr := fs.String("listen", ":8080", "address for /healthz and /readyz")
	leaderElect := fs.Bool("leader-elect", true, "only reconcile while holding the Lease")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig path; empty means in-cluster, then $KUBECONFIG")
	version := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version {
		fmt.Println(name, stub.Version)
		return 0
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("component", name)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, log, *addr, *kubeconfig, *leaderElect); err != nil {
		log.Error("stopped", "err", err)
		return 1
	}
	return 0
}

func kubeClient(kubeconfig string) (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if kubeconfig != "" || err != nil {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		rules.ExplicitPath = kubeconfig
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	return kubernetes.NewForConfig(cfg)
}

func cspClient() (csp.Client, error) {
	switch kind := config.String(config.EnvCSP, mock.Name); kind {
	case mock.Name:
		url := config.String(config.EnvCSPURL, "")
		if url == "" {
			return nil, fmt.Errorf("%s is not set", config.EnvCSPURL)
		}
		return mock.New(url), nil
	default:
		return nil, fmt.Errorf("%s=%q: only %q is built", config.EnvCSP, kind, mock.Name)
	}
}

func serve(ctx context.Context, log *slog.Logger, addr, kubeconfig string, leaderElect bool) error {
	cfg, err := controller.ConfigFromEnv()
	if err != nil {
		return err
	}
	st, err := storeopen.FromEnv(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	kube, err := kubeClient(kubeconfig)
	if err != nil {
		return err
	}
	cspc, err := cspClient()
	if err != nil {
		return err
	}

	// Repairs are never run for real unless dry-run is switched off. Even
	// then a reboot is only performed when the k3d Infra is selected, and
	// so is a recreate; evidence collection is always recorded only.
	dryRun := config.Bool(config.EnvDryRun, true)
	var exec controller.Executor = controller.NewKubeExecutor(kube, st, cfg)
	if dryRun {
		exec = controller.NewDryRunExecutor(exec, log)
	}
	var infra controller.Infra = controller.NewDryRunInfra(log)
	if kind := config.String(controller.EnvInfra, "dry-run"); !dryRun && kind == controller.InfraK3d {
		infra = controller.NewK3dInfra(kube, st, cfg, log)
	} else if kind != "dry-run" && kind != controller.InfraK3d {
		return fmt.Errorf("unknown %s %q (want dry-run or %s)", controller.EnvInfra, kind, controller.InfraK3d)
	}
	c, err := controller.New(cfg, controller.Deps{
		Store: st, Kube: kube, CSP: cspc, Log: log, Executor: exec,
		Infra: infra, Evidence: controller.NewDryRunEvidence(log),
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	// Ready as soon as it serves: a standby replica is ready too.
	srv := &http.Server{Handler: controller.Handler(func() bool { return true }), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(ln) }()
	log.Info("started", "version", stub.Version, "addr", ln.Addr().String(), "dry_run", dryRun,
		"controller_id", cfg.ControllerID, "namespace", cfg.Namespace, "leader_elect", leaderElect)

	loop := func(ctx context.Context) {
		if err := c.Run(ctx); err != nil {
			errc <- err
		}
	}
	go func() {
		if !leaderElect {
			loop(ctx)
			return
		}
		err := controller.RunWithLeaderElection(ctx, kube, cfg.Namespace, cfg.PodName, log, loop)
		if err == nil && ctx.Err() == nil {
			err = errors.New("lost the leader lease")
		}
		errc <- err
	}()

	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
