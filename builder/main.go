package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/kubeclient"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/server"
)

func main() {
	httpsAddr := flag.String("https-addr", ":8443", "HTTPS address for the API")
	healthAddr := flag.String("health-addr", ":8080", "plain HTTP address for /healthz and /readyz only")
	tlsCert := flag.String("tls-cert", "/var/run/secrets/tls/tls.crt", "Path to TLS certificate")
	tlsKey := flag.String("tls-key", "/var/run/secrets/tls/tls.key", "Path to TLS key")
	modifyISO := flag.String("modify-iso", "", "Patch a mounted Windows ISO for unattended EFI (El Torito noprompt) and exit")
	flag.Parse()

	if strings.TrimSpace(*modifyISO) != "" {
		if err := patchISONoprompt(*modifyISO); err != nil {
			log.Fatalf("modify-iso: %v", err)
		}
		return
	}

	workNS := envOr("POD_NAMESPACE", "oct-windows-builder")
	goldenNS := envOr("GOLDEN_IMAGE_NAMESPACE", "openshift-virtualization-os-images")
	templateNS := envOr("TEMPLATE_NAMESPACE", "openshift")

	k8s, k8sErr := NewK8sClient()
	if k8sErr != nil {
		logf("K8s client unavailable: %v — start/list will fail until in-cluster", k8sErr)
	}
	mgr := NewManager(k8s, workNS, goldenNS, templateNS)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Caller authorization (backend-security-kit): every request is checked with the
	// user's own token against the permission table in authz.go. The serving
	// certificate, ServiceAccount token and cluster CA are always verified.
	kc, err := kubeclient.InCluster()
	if err != nil {
		log.Fatalf("in-cluster client: %v", err)
	}
	policy := auth.NewPolicySource(kc, 0, nil)
	go policy.Run(ctx)
	authz, err := auth.New(auth.Options{
		Extension: "oct-windows-builder",
		Mode:      auth.ModeFromEnv(), // the Deployment sets AUTH_MODE=enforce
		Client:    kc,
		Policy:    policy,
	}, mgr.routes())
	if err != nil {
		log.Fatalf("permission table: %v", err)
	}
	mgr.access, mgr.mode = kc, authz.EffectiveMode
	logf("API on %s (HTTPS, auth mode %s), health on %s (workNS=%s goldenNS=%s)", *httpsAddr, authz.EffectiveMode(), *healthAddr, workNS, goldenNS)

	// HTTPS only; the plain port serves health checks and nothing else.
	if err := server.Run(ctx, server.Config{
		Addr:       *httpsAddr,
		HealthAddr: *healthAddr,
		CertFile:   *tlsCert,
		KeyFile:    *tlsKey,
		Handler:    mgr.withBuildTarget(authz.Handler()),
	}); err != nil {
		log.Fatalf("server: %v", err)
	}
}
