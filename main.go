package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "embed"

	"github.com/chainbound/apollo/chainservice"
	"github.com/chainbound/apollo/db"
	"github.com/chainbound/apollo/dsl"
	"github.com/chainbound/apollo/log"
	"github.com/chainbound/apollo/output"
	"github.com/chainbound/apollo/runner"
	"github.com/chainbound/apollo/state"
	"github.com/chainbound/apollo/types"
	"github.com/rs/zerolog"

	"github.com/urfave/cli/v2"
)

//go:embed config.example.yml
var cfg []byte

//go:embed schema.example.hcl
var schema []byte

var logger zerolog.Logger

func main() {
	var opts types.ApolloOpts
	logger = log.NewLogger("main")

	app := &cli.App{
		Name:  "apollo",
		Usage: "Run the chain analyzer",
		Flags: BuildFlags(&opts),
		Commands: []*cli.Command{
			{
				Name:  "init",
				Usage: "Initialize apollo by creating the configs",
				Action: func(c *cli.Context) error {
					if err := Init(); err != nil {
						return err
					}

					return nil
				},
			},
		},
		Action: func(c *cli.Context) error {
			err := Run(opts)
			return err
		},
	}

	err := app.Run(os.Args)

	if err != nil {
		logger.Fatal().Err(err).Msg("running app")
	}
}

func Init() error {
	p, err := os.UserConfigDir()
	if err != nil {
		return err
	}

	dirPath := path.Join(p, "apollo")
	_, err = os.Stat(dirPath)
	if os.IsNotExist(err) {
		err := os.MkdirAll(dirPath, 0744)
		if err != nil {
			return err
		}
	}

	configPath := path.Join(dirPath, "config.yml")
	if err := os.WriteFile(configPath, cfg, 0644); err != nil {
		return err
	}
	fmt.Println("config written", configPath)

	schemaPath := path.Join(dirPath, "schema.hcl")
	if err := os.WriteFile(schemaPath, schema, 0644); err != nil {
		return err
	}
	fmt.Println("schema written", schemaPath)

	return nil
}

// schemaResultWriter adapts the schema's save-block evaluation and the output
// handler to runner.ResultWriter. A failed write (any output returning an
// error) bubbles up so the runner does not confirm the current block.
//
// All queries share one DynamicSchema whose EvalContext is mutated in place by
// EvalSave, so save evaluation plus output writing is serialized here. The
// expensive network collection still runs concurrently per query; only the
// in-memory evaluation/output step is, matching the original single-consumer
// design.
type schemaResultWriter struct {
	mu     sync.Mutex
	schema *dsl.DynamicSchema
	out    *output.OutputHandler
	svc    *chainservice.ChainService
}

func (w *schemaResultWriter) Write(queryName string, result types.CallResult) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	save, err := w.schema.EvalSave(w.svc, result)
	if err != nil {
		return fmt.Errorf("evaluating save block: %w", err)
	}

	// Result got filtered out by the query's filter block: nothing to write,
	// but the event was still collected successfully.
	if save == nil {
		return nil
	}

	if err := w.out.HandleResult(result.QueryName, save); err != nil {
		return fmt.Errorf("handling result: %w", err)
	}

	return nil
}

// isHistoricalEventQuery reports whether a query is an event query running in
// historical mode. Those are the queries covered by the resumable runner.
// Method queries and realtime event queries keep their existing code paths.
func isHistoricalEventQuery(query *dsl.QuerySchema, realtime bool) bool {
	if realtime {
		return false
	}

	return query.HasContractEvents() || query.HasGlobalEvents()
}

// buildQueryIdentity computes the stable progress key for a query from the
// schema elements that determine its output.
func buildQueryIdentity(query *dsl.QuerySchema) string {
	specs := make([]state.EventSpec, 0)

	for _, cs := range query.ContractSchemas {
		for _, event := range cs.Events {
			specs = append(specs, state.EventSpec{
				Event:   event.Name(),
				Address: cs.Address_,
				Outputs: append([]string(nil), event.Outputs()...),
			})
		}
	}

	for _, event := range query.EventSchemas {
		specs = append(specs, state.EventSpec{
			Event:   event.Name(),
			Outputs: append([]string(nil), event.Outputs()...),
		})
	}

	return state.QueryIdentity(query.Name, string(query.Chain), uint64(query.StartBlock), uint64(query.EndBlock), specs)
}

func Run(opts types.ApolloOpts) error {
	lvl := zerolog.Level(int8(opts.LogLevel))
	logger.Info().Int("log_level", int(lvl)).Msg("logger")
	zerolog.SetGlobalLevel(lvl)

	var pdb *db.DB

	confDir, err := ConfigDir()
	if err != nil {
		return err
	}

	confPath, err := ConfigPath()
	if err != nil {
		return err
	}

	cfg, err := NewConfig(confPath)
	if err != nil {
		return err
	}

	schema, err := dsl.NewSchema(confDir)
	if err != nil {
		return err
	}

	// Validate the schema
	if err := schema.Validate(opts); err != nil {
		return err
	}

	cfg.DbSettings.DefaultTimeout = time.Second * 20

	if opts.Db {
		pdb, err = db.NewDB(cfg.DbSettings).Connect()
		if err != nil {
			return err
		}
	}

	defaultTimeout := time.Second * 30

	// Root context: canceled on SIGINT/SIGTERM. Every network call and the
	// collection loop inherit it, so an interrupt stops fetching new work while
	// the block currently being written is allowed to finish.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	service := chainservice.NewChainService(defaultTimeout, opts.RateLimit, opts.LogParts, cfg.Rpc)

	out := output.NewOutputHandler()

	if opts.Db {
		out = out.WithDB(pdb)
	}

	if opts.Csv {
		out = out.WithCsv(output.NewCsvHandler())
	}

	if opts.Stdout {
		out = out.WithStdOut()
	}

	// Open the resumable progress store next to the other apollo config files.
	progressDir := path.Join(confDir, "progress")
	store, err := state.OpenStore(progressDir)
	if err != nil {
		return fmt.Errorf("opening progress store: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error().Err(err).Msg("closing progress store")
		}
	}()

	// Resolve block ranges per query (start/end/interval may be time based).
	for _, query := range schema.QuerySchemas {
		query.StartBlock = schema.StartBlock
		query.EndBlock = schema.EndBlock
		query.BlockInterval = schema.BlockInterval

		if !opts.Realtime {
			if schema.StartBlock == 0 && schema.StartTime != 0 {
				query.StartBlock, err = service.BlockByTimestamp(ctx, query.Chain, schema.StartTime)
				if err != nil {
					return err
				}
			}

			if schema.EndBlock == 0 && schema.EndTime != 0 {
				query.EndBlock, err = service.BlockByTimestamp(ctx, query.Chain, schema.EndTime)
				if err != nil {
					return err
				}
			}

			if schema.BlockInterval == 0 && schema.TimeInterval != 0 {
				query.BlockInterval, err = service.SecondsToBlockInterval(ctx, query.Chain, schema.TimeInterval)
				if err != nil {
					return err
				}
			}
		}
	}

	writer := &schemaResultWriter{schema: schema, out: out, svc: service}

	var (
		wg         sync.WaitGroup
		errMu      sync.Mutex
		queryErrs  []error
		legacyJobs []chainservice.LegacyJob
	)

	for i, query := range schema.QuerySchemas {
		// Make sure there is a client for the query's chain.
		if err := service.ConnectClient(ctx, query.Chain); err != nil {
			return fmt.Errorf("connecting to chain %s: %w", query.Chain, err)
		}

		if !isHistoricalEventQuery(query, opts.Realtime) {
			legacyJobs = append(legacyJobs, chainservice.LegacyJob{Index: i, Query: query})
			continue
		}

		wg.Add(1)
		go func(query *dsl.QuerySchema) {
			defer wg.Done()

			queryKey := buildQueryIdentity(query)
			collector := chainservice.NewHistoricalEventCollector(service, query)
			histRunner := runner.NewHistoricalRunner(collector, writer, store)

			if err := histRunner.Run(
				ctx,
				queryKey,
				query.Name,
				uint64(query.StartBlock),
				uint64(query.EndBlock),
				opts.WindowSize,
			); err != nil {
				errMu.Lock()
				queryErrs = append(queryErrs, fmt.Errorf("query %q: %w", query.Name, err))
				errMu.Unlock()
			}
		}(query)
	}

	// Legacy path: method queries and realtime event/method queries still use
	// the channel based ChainService.Start machinery.
	if len(legacyJobs) > 0 {
		if err := runLegacyQueries(ctx, service, schema, opts, legacyJobs, writer); err != nil {
			errMu.Lock()
			queryErrs = append(queryErrs, err)
			errMu.Unlock()
		}
	}

	wg.Wait()

	// Flush and close outputs only after every writer has stopped.
	if err := out.Close(); err != nil {
		logger.Error().Err(err).Msg("closing output handler")
	}

	service.DumpMetrics()

	if len(queryErrs) > 0 {
		// Return a combined error so a non-zero exit code reflects failed
		// collection, while independent queries keep their own confirmed
		// progress and will resume on the next run.
		return joinErrors(queryErrs...)
	}

	if ctx.Err() == context.Canceled {
		logger.Warn().Msg("interrupted, all confirmed progress has been saved")
	}

	return nil
}

// multiError bundles the errors of independently failing queries. It is the
// Go 1.18-compatible equivalent of errors.Join: the run fails (non-zero exit
// code) but every per-query error is preserved in the message.
type multiError struct {
	errs []error
}

func (m *multiError) Error() string {
	var b strings.Builder
	for i, err := range m.errs {
		if i > 0 {
			b.WriteString("; ")
		}

		b.WriteString(err.Error())
	}

	return b.String()
}

// Unwrap returns the first wrapped error so errors.Is/As keep working.
func (m *multiError) Unwrap() error {
	if len(m.errs) == 0 {
		return nil
	}

	return m.errs[0]
}

// joinErrors combines the non-nil errors into one, or returns nil when there
// are none.
func joinErrors(errs ...error) error {
	nonNil := make([]error, 0, len(errs))
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}

	if len(nonNil) == 0 {
		return nil
	}

	return &multiError{errs: nonNil}
}

// runLegacyQueries keeps the pre-existing behavior for method queries and
// realtime mode. Results are written through the same writer adapter, but this
// path does not persist block progress (it is outside the resumable historical
// event scope).
func runLegacyQueries(
	ctx context.Context,
	service *chainservice.ChainService,
	schema *dsl.DynamicSchema,
	opts types.ApolloOpts,
	jobs []chainservice.LegacyJob,
	writer *schemaResultWriter,
) error {
	chainResults := make(chan types.CallResult)

	go func() {
		service.RunLegacy(ctx, schema, opts, jobs, chainResults)
	}()

	for {
		select {
		case <-ctx.Done():
			// Realtime queries never finish on their own; an interrupt ends the
			// drain loop so Run can return and the process exits cleanly. The
			// producer goroutine is torn down together with the process.
			logger.Warn().Msg("interrupted, stopping legacy query handling")
			return nil
		case res, ok := <-chainResults:
			if !ok {
				// All historical legacy queries completed.
				return nil
			}

			if res.Err != nil {
				logger.Warn().Str("chain", string(res.Chain)).Msg(res.Err.Error())
				continue
			}

			if err := writer.Write(res.QueryName, res); err != nil {
				return err
			}
		}
	}
}
