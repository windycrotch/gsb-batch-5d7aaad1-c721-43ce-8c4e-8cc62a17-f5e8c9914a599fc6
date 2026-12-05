// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	goflag "flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"time"

	authenticationv1alpha1 "github.com/gardener/oidc-webhook-authenticator/apis/authentication/v1alpha1"
	"github.com/gardener/oidc-webhook-authenticator/cmd/oidc-webhook-authenticator/app/options"
	authcontroller "github.com/gardener/oidc-webhook-authenticator/controllers/authentication"
	"github.com/gardener/oidc-webhook-authenticator/internal/defaultervalidator"
	"github.com/gardener/oidc-webhook-authenticator/internal/filters"
	generichandlers "github.com/gardener/oidc-webhook-authenticator/internal/handlers"
	"github.com/gardener/oidc-webhook-authenticator/internal/lifecycle"
	"github.com/gardener/oidc-webhook-authenticator/webhook/authentication"
	"github.com/gardener/oidc-webhook-authenticator/webhook/metrics"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/request/x509"
	genericapifilters "k8s.io/apiserver/pkg/endpoints/filters"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/component-base/cli/globalflag"
	"k8s.io/component-base/version/verflag"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// NewOIDCWebhookAuthenticatorCommand is the root command for OIDC webhook authenticator.
func NewOIDCWebhookAuthenticatorCommand(ctx context.Context) *cobra.Command {
	opt := options.NewOptions()
	conf := &options.Config{}
	setupLogger := ctrl.Log.WithName("setup")
	zapOpts := zap.Options{}

	cmd := &cobra.Command{
		Use: "oidc-webhook-authenticator",
		Run: func(cmd *cobra.Command, _ []string) {
			verflag.PrintAndExitIfRequested()
			cliflag.PrintFlags(cmd.Flags())

			ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

			err := opt.ApplyTo(conf)
			if err != nil {
				setupLogger.Error(err, "cannot apply options")

				os.Exit(1)
			}

			err = run(ctx, conf, setupLogger)
			if err != nil {
				setupLogger.Error(err, "cannot run")

				os.Exit(1)
			}
		},
		PreRunE: func(_ *cobra.Command, _ []string) error {
			var err error

			errors := opt.Validate()
			if len(errors) > 0 {
				err = utilerrors.NewAggregate(errors)
			}

			return err
		},
	}

	fs := cmd.Flags()
	verflag.AddFlags(fs)

	opt.AddFlags(fs)
	globalflag.AddGlobalFlags(fs, "global")

	zapOpts.BindFlags(goflag.CommandLine)
	fs.AddGoFlagSet(goflag.CommandLine)

	return cmd
}

func run(ctx context.Context, opts *options.Config, setupLog logr.Logger) error {
	scheme := runtime.NewScheme()

	err := clientgoscheme.AddToScheme(scheme)
	if err != nil {
		return err
	}

	err = authenticationv1alpha1.AddToScheme(scheme)
	if err != nil {
		return err
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: server.Options{
			BindAddress: "0",
		},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    0,
			CertDir: "",
		}),
		LeaderElection: false,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		return err
	}

	shutdownGate := lifecycle.NewGate()

	authReconciler := &authcontroller.OpenIDConnectReconciler{
		Client:       mgr.GetClient(),
		Log:          ctrl.Log.WithName("controllers").WithName("OpenIDConnect"),
		Scheme:       mgr.GetScheme(),
		Gate:         shutdownGate,
		ResyncPeriod: opts.ResyncPeriod.Duration,
	}

	if err = (authReconciler).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "OpenIDConnect")
		return err
	}

	authWH := &authentication.Webhook{
		Authenticator: authReconciler,
		Log:           ctrl.Log.WithName("webhooks").WithName("TokenReview"),
	}

	inFlight := newInFlightTracker()

	handler, err := newHandler(opts, authWH, mgr.GetScheme(), shutdownGate, inFlight)
	if err != nil {
		setupLog.Error(err, "problem initializing handler")
		return err
	}

	srv := &http.Server{
		Addr:         opts.AuthServerConfig.Address,
		Handler:      handler,
		TLSConfig:    opts.AuthServerConfig.TLSConfig,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	srvCh := make(chan error)
	serverCtx, cancelSrv := context.WithCancel(ctx)

	mgrCh := make(chan error)
	mgrCtx, cancelMgr := context.WithCancel(ctx)

	go func(ch chan<- error) {
		defer cancelSrv()
		ch <- mgr.Start(mgrCtx)
	}(mgrCh)

	go func(ch chan<- error) {
		defer cancelMgr()
		ch <- runServer(serverCtx, srv, authReconciler, inFlight)
	}(srvCh)

	select {
	case err := <-mgrCh:
		return errors.Join(err, <-srvCh)
	case err := <-srvCh:
		return errors.Join(err, <-mgrCh)
	}
}

func newHandler(opts *options.Config, authWH *authentication.Webhook, scheme *runtime.Scheme, shutdownGate *lifecycle.Gate, inFlight *inFlightTracker) (http.Handler, error) {
	const (
		authPath       = "/validate-token"
		defaultingPath = "/webhooks/mutating"
		validatingPath = "/webhooks/validating"
		metricsPath    = "/metrics"
		livezPath      = "/livez"
		readyzPath     = "/readyz"
		healthzPath    = "/healthz"
	)

	defaulterValidator := &defaultervalidator.DefaulterValidator{}

	mutatingLogger := ctrl.Log.WithName("webhooks").WithName("Mutating")
	defaultingWebhook := admission.WithDefaulter(scheme, defaulterValidator)
	defaultingWebhook.LogConstructor = func(_ logr.Logger, _ *admission.Request) logr.Logger {
		return mutatingLogger
	}

	validatingLogger := ctrl.Log.WithName("webhooks").WithName("Validating")
	validatingWebhook := admission.WithValidator(scheme, defaulterValidator)
	validatingWebhook.LogConstructor = func(_ logr.Logger, _ *admission.Request) logr.Logger {
		return validatingLogger
	}

	handlers := map[string]http.Handler{
		authPath:       filters.WithAllowedMethod(http.MethodPost, genericapifilters.WithCacheControl(authWH.Build())),
		defaultingPath: filters.WithAllowedMethod(http.MethodPost, genericapifilters.WithCacheControl(defaultingWebhook)),
		validatingPath: filters.WithAllowedMethod(http.MethodPost, genericapifilters.WithCacheControl(validatingWebhook)),
		metricsPath:    filters.WithAllowedMethod(http.MethodGet, genericapifilters.WithCacheControl(promhttp.Handler())),
		livezPath:      filters.WithAllowedMethod(http.MethodGet, generichandlers.Ping()),
		readyzPath:     filters.WithAllowedMethod(http.MethodGet, generichandlers.Ping()),
		healthzPath:    filters.WithAllowedMethod(http.MethodGet, generichandlers.Ping()),
	}

	var auth authenticator.Request = &noOpAuthenticator{}
	if opts.AuthServerConfig.ClientCAProvider != nil {
		auth = x509.NewDynamic(opts.AuthServerConfig.ClientCAProvider.VerifyOptions, x509.CommonNameUserConversion)
	}

	// ensure that we have an actual map and not nil
	alwaysAllowPaths := map[string]struct{}{}
	if opts.AuthServerConfig.AuthenticationAlwaysAllowPaths != nil {
		alwaysAllowPaths = maps.Clone(opts.AuthServerConfig.AuthenticationAlwaysAllowPaths)
	}

	// add the authentication filter to not skipped paths
	for path, handler := range handlers {
		if _, ok := alwaysAllowPaths[path]; !ok {
			handlers[path] = filters.WithAuthentication(auth, handler)
		}
	}

	// instrument some of the handlers with additional metrics
	handlers[authPath] = metrics.InstrumentedHandler(authPath, handlers[authPath])
	handlers[validatingPath] = metrics.InstrumentedHandler(validatingPath, handlers[validatingPath])
	handlers[defaultingPath] = metrics.InstrumentedHandler(defaultingPath, handlers[defaultingPath])

	// Once shutdown starts, new token validation requests must fail fast with
	// 503 instead of reaching the authenticator. Requests already in flight are
	// tracked and drained with a bounded timeout in runServer.
	handlers[authPath] = filters.WithShutdownGate(shutdownGate, handlers[authPath])
	handlers[authPath] = inFlight.track(handlers[authPath])

	recorder := http.NewServeMux()
	for path, handler := range handlers {
		recorder.Handle(path, handler)
	}
	// "/" matches all paths that are not matched by other registered paths
	// see https://pkg.go.dev/net/http#ServeMux
	recorder.Handle("/", filters.WithAuthentication(auth, generichandlers.NotFound()))
	return recorder, nil
}

// noOpAuthenticator implements [authenticator.Request]
type noOpAuthenticator struct{}

var _ authenticator.Request = (*noOpAuthenticator)(nil)

func (a *noOpAuthenticator) AuthenticateRequest(_ *http.Request) (*authenticator.Response, bool, error) {
	return nil, true, nil
}

// shutdownGracePeriod bounds how long in-flight requests are given to finish
// after the process receives a termination signal. Requests that do not
// complete in time are abandoned when the server closes their connections.
const shutdownGracePeriod = 5 * time.Second

// runServer starts the webhook server. It returns if context is canceled or the server cannot start initially.
//
// On context cancellation (termination signal) it first marks the process as
// shutting down so that new /validate-token requests get a 503 and no further
// rebuild result can be published. The listener stays open during the drain so
// that new connections are accepted and answered with 503 instead of being
// refused. In-flight requests are given at most shutdownGracePeriod to finish;
// afterwards the server is closed forcibly, which closes the remaining
// connections that clients observe as reset or failed requests.
func runServer(ctx context.Context, srv *http.Server, reconciler shutdownMarker, inFlight *inFlightTracker) error {
	errCh := make(chan error, 1)
	l := ctrl.Log.WithName("authentication-server")
	go func() {
		l.Info("starts listening", "address", srv.Addr)
		if err := srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("authentication server failed serving content: %w", err)
			return
		}
		l.Info("server stopped listening")
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		l.Info("shutting down")
		// Flip the gate first: new token validation requests now get a 503 and
		// no further rebuild result can be committed. The listener is kept open
		// for the whole grace period deliberately so that those 503 responses
		// can actually be delivered instead of connection refusals.
		reconciler.MarkShuttingDown()

		graceTimer := time.NewTimer(shutdownGracePeriod)
		defer graceTimer.Stop()

		select {
		case <-inFlight.Drained():
			// All in-flight requests completed early; keep serving 503 to new
			// requests until the grace period has fully elapsed.
			<-graceTimer.C
		case <-graceTimer.C:
			// The grace period elapsed while requests were still in flight.
		}

		remaining := inFlight.InFlight()
		// Close the server: this closes the listener and every open connection.
		// Clients of requests that did not finish in time observe a reset or
		// failed request instead of a response.
		if err := srv.Close(); err != nil {
			return fmt.Errorf("authentication server close failed: %w", err)
		}
		if remaining > 0 {
			return fmt.Errorf("authentication server shutdown timed out after %s with %d in-flight request(s)", shutdownGracePeriod, remaining)
		}
		l.Info("shutdown successful")
		return nil
	}
}

// shutdownMarker is implemented by the OpenIDConnect reconciler to flip the
// shared shutdown gate.
type shutdownMarker interface {
	MarkShuttingDown()
}
