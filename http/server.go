package http

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/weeb-vip/gateway-proxy/config"
	"github.com/weeb-vip/gateway-proxy/http/middlewares"
	"github.com/weeb-vip/gateway-proxy/internal/cache"
	"github.com/weeb-vip/gateway-proxy/internal/handlers"
	"github.com/weeb-vip/gateway-proxy/internal/jwt"
	"github.com/weeb-vip/gateway-proxy/internal/keys"
	"github.com/weeb-vip/gateway-proxy/internal/logger"
	"github.com/weeb-vip/gateway-proxy/internal/poller"
	"github.com/weeb-vip/gateway-proxy/metrics"
	"github.com/weeb-vip/gateway-proxy/tracing"
)

func Start(cfg *config.Config, formatter logrus.Formatter) error {
	// Initialize context
	ctx := context.Background()

	// Initialize structured logging
	logger.Logger(
		logger.WithServerName(cfg.APPConfig.APPName),
		logger.WithVersion(cfg.APPConfig.Version),
		logger.WithEnvironment(cfg.APPConfig.Env),
	)

	log := logger.Get()
	log.Info().Msg("Initializing telemetry...")

	// Initialize tracing
	tracedCtx, err := tracing.InitTracing(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Failed to initialize tracing")
		return fmt.Errorf("failed to initialize tracing: %w", err)
	}

	// Setup graceful shutdown for tracing
	defer func() {
		log.Info().Msg("Shutting down tracing...")
		if shutdownErr := tracing.Shutdown(context.Background()); shutdownErr != nil {
			log.Error().Err(shutdownErr).Msg("Error shutting down tracing")
		}
	}()

	// Keep logrus for compatibility
	logrus.SetFormatter(formatter)

	jwtParser, err := getJWTParser(cfg)
	if err != nil {
		return err
	}

	log.Info().
		Str("proxy_host", cfg.ProxyURL.Host).
		Int("port", cfg.Port).
		Str("service", cfg.APPConfig.APPName).
		Str("version", cfg.APPConfig.Version).
		Str("environment", cfg.APPConfig.Env).
		Msg("Starting gateway proxy server")

	fmt.Printf("proxy requests to: %s\n", cfg.ProxyURL.Host)
	fmt.Println(fmt.Sprintf("listening on http://localhost:%d", cfg.Port))

	mux := http.NewServeMux()

	// Add metrics endpoint for Prometheus scraping
	_ = metrics.GetAppMetrics() // Initialize metrics
	if prometheusClient := metrics.NewPrometheusInstance(); prometheusClient != nil {
		mux.Handle("/metrics", prometheusClient.Handler())
		log.Info().Msg("Metrics endpoint available at /metrics")
	}

	// Liveness/readiness endpoint.
	//
	// Deliberately answers from this process alone: no proxy call, no router,
	// no Redis. It reports "this process is up and serving HTTP" and nothing
	// more, which is the only question a probe should be asking.
	//
	// The probes used to request /graphql?query={__typename}, which proxies
	// through to cosmo-router. That made the router a liveness dependency of
	// every gateway pod, and because they all share one router they all failed
	// the same check within the same period -- kubelet then restarted the
	// entire fleet at once. A slow router became a total outage for every user
	// rather than degraded responses for some.
	//
	// Registered before mux.Handle("/") and unconditionally, unlike /metrics,
	// which only exists when the Prometheus instance initialises and otherwise
	// falls through to the proxy handler.
	mux.HandleFunc("/healthcheck", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	// robots.txt is answered here, like /healthcheck, so crawlers are told
	// to stay out without a round trip to the router.
	mux.HandleFunc("/robots.txt", handlers.Robots)

	// Create cache if enabled
	var graphqlCache *cache.GraphQLCache
	if cfg.CacheEnabled {
		cacheTTL := time.Duration(cfg.CacheTTLMinutes) * time.Minute
		var err error
		graphqlCache, err = cache.NewGraphQLCache(cfg, cacheTTL)
		if err != nil {
			log.Error().Err(err).Msg("Failed to initialize Redis cache")
			return fmt.Errorf("failed to initialize Redis cache: %w", err)
		}
		log.Info().
			Dur("ttl", cacheTTL).
			Msg("GraphQL Redis cache enabled")

		// Setup graceful shutdown for Redis
		defer func() {
			if graphqlCache != nil {
				if closeErr := graphqlCache.Close(); closeErr != nil {
					log.Error().Err(closeErr).Msg("Error closing Redis connection")
				}
			}
		}()
	}

	// Build middleware chain
	var handler http.Handler = handlers.GetProxy(cfg, jwtParser)

	// Add middlewares in reverse order (innermost first)
	handler = middlewares.Logger()(handler)
	handler = middlewares.MetricsMiddleware()(handler)
	handler = middlewares.Tracer()(handler)

	// Add cache middleware if enabled
	if cfg.CacheEnabled && graphqlCache != nil {
		handler = middlewares.GraphQLCacheMiddleware(graphqlCache, cfg)(handler)
	}

	handler = middlewares.CORS(cfg)(handler)

	mux.Handle("/", handler)

	// Use traced context for the server (although http.ListenAndServe doesn't directly use it)
	_ = tracedCtx

	return http.ListenAndServe(fmt.Sprintf(":%d", cfg.Port), mux)
}

func getMinimumDuration(askedDuration time.Duration, minimumDuration time.Duration) time.Duration {
	if askedDuration < minimumDuration {
		return minimumDuration
	}

	return askedDuration
}

func getJWTParser(cfg *config.Config) (jwt.Parser, error) {
	fetcher := keys.NewFetcher(cfg.GraphQLEndpoint)

	p, err := poller.KeysWithOptions(fetcher, poller.Options{
		MissRefetchMinInterval:  time.Duration(cfg.KeysMissRefetchMinIntervalSeconds) * time.Second,
		NegativeCacheTTL:        time.Duration(cfg.KeysNegativeCacheTTLSeconds) * time.Second,
		NegativeCacheMaxEntries: int(cfg.KeysNegativeCacheMaxEntries),
	})
	if err != nil {
		return nil, err
	}

	requestedDuration := time.Duration(cfg.KeysPollingDurationMinutes) * time.Minute
	p.SetupBackgroundPolling(getMinimumDuration(requestedDuration, time.Minute))

	return jwt.NewParser(p), nil
}
