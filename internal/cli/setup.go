package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/dialer"
	"goivr/internal/store"
)

// setupReloadInterval is how long a live run takes to notice a `setup` written
// while it dials: the reload rides on the heartbeat tick, which is 5 s
// (HeartbeatInterval in run.go). It is only used to phrase the note printed by
// `setup`, never to schedule anything.
const setupReloadInterval = 5 * time.Second

// setupDefaults are the values a brand-new campaign starts from. They mirror
// the DEFAULT clauses of the `campaigns` table so `setup` and a raw INSERT
// agree on what "not configured yet" means.
func setupDefaults() store.Campaign {
	return store.Campaign{
		Context:      "ivr-marca1",
		Exten:        "s",
		CPS:          1,
		MaxChannels:  10,
		BatchSize:    0,
		DrainTimeout: 60 * time.Second,
		CallTimeout:  120 * time.Second,
		HookWorkers:  4,
		Status:       store.CampaignStatusActive,
		// The retry policy is off by default and the outcomes are the two
		// failures a second pass can win: BUSY and NO_ANSWER.
		MaxAttempts:   0,
		RetryOutcomes: []store.LeadState{store.StateBusy, store.StateNoAnswer},
		// The auto-reset policy is on by default and unlimited: when a run
		// exhausts its PENDING leads it recycles the ACTIVE lists and keeps
		// dialing until it is stopped.
		AutoReset:      true,
		AutoResetLimit: 0,
		AMI: store.AMIConfig{
			Host: "127.0.0.1",
			Port: 5038,
			User: "goivr",
		},
	}
}

func newSetupCmd(a *app) *cobra.Command {
	var (
		campaignRef string

		trunk        string
		contextName  string
		exten        string
		webhookURL   string
		cps          float64
		maxChannels  int
		numberPrefix string
		originator   string
		batchSize    int
		drainTime    time.Duration
		callTime     time.Duration
		workers      int

		amiHost   string
		amiPort   int
		amiUser   string
		amiSecret string

		maxAttempts   int
		retryOutcomes string

		autoReset      bool
		autoResetLimit int

		dryRun bool
	)
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Store the configuration of a campaign without dialing",
		Long: `Writes the whole configuration of a campaign into SQLite and nothing else:
no AMI connection, no call, no lead touched. It creates the campaign when it
does not exist yet (so it can be prepared before importing the CSV) and updates
it in place otherwise.

` + "`run`" + ` reads only this row, so every parameter it needs lives here: the trunk, the
dialplan context and extension, the CPS limit, the channel cap, the number
prefix, the caller id, the webhook URL and workers, the timeouts and the AMI
endpoint including the secret. Flags that are not passed keep the value already
stored, which makes it safe to change a single parameter:

  goivr setup --campaign promo --cps 8

The AMI secret is stored in plain text inside the SQLite file: keep the database
file 0600 and restrict who can read it. It is never printed: the report says
"set" or "unset". When the column is empty ` + "`run`" + ` still falls back to
$GOIVR_AMI_SECRET, and --ami-secret defaults to that variable too.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ref := strings.TrimSpace(campaignRef)
			if ref == "" {
				return fmt.Errorf("--campaign is required")
			}
			ctx := commandContext(cmd)

			// Base the new row on what is already stored so an unchanged flag
			// keeps its value instead of resetting it to the default.
			cfg := setupDefaults()
			existing, err := st.ResolveCampaign(ctx, ref)
			switch {
			case err == nil:
				cfg = *existing
			case refIsCampaignID(ref):
				// A numeric id that does not exist cannot be the name of a
				// campaign created by `import`: reject it instead of silently
				// creating a campaign literally called "42".
				return err
			}
			cfg.Name = campaignNameFor(ref, existing)

			// Only flags the operator actually typed override the stored row.
			changed := cmd.Flags().Changed
			if changed("trunk") {
				cfg.Trunk = trunk
			}
			if changed("context") {
				cfg.Context = contextName
			}
			if changed("exten") {
				cfg.Exten = exten
			}
			if changed("webhook") {
				cfg.WebhookURL = webhookURL
			}
			if changed("cps") {
				cfg.CPS = cps
			}
			if changed("max-channels") {
				cfg.MaxChannels = maxChannels
			}
			if changed("number-prefix") {
				cfg.NumberPrefix = numberPrefix
			}
			if changed("originator") {
				cfg.Originator = originator
			}
			if changed("batch-size") {
				cfg.BatchSize = batchSize
			}
			if changed("drain-timeout") {
				cfg.DrainTimeout = drainTime
			}
			if changed("call-timeout") {
				cfg.CallTimeout = callTime
			}
			if changed("webhook-workers") {
				cfg.HookWorkers = workers
			}
			if changed("ami-host") {
				cfg.AMI.Host = amiHost
			}
			if changed("ami-port") {
				cfg.AMI.Port = amiPort
			}
			if changed("ami-user") {
				cfg.AMI.User = amiUser
			}
			if changed("ami-secret") {
				cfg.AMI.Secret = amiSecret
			}
			if changed("max-attempts") {
				cfg.MaxAttempts = maxAttempts
			}
			if changed("retry-outcomes") {
				states, err := store.ParseRetryOutcomes(retryOutcomes)
				if err != nil {
					return err
				}
				cfg.RetryOutcomes = states
			}
			if changed("auto-reset") {
				cfg.AutoReset = autoReset
			}
			if changed("auto-reset-limit") {
				cfg.AutoResetLimit = autoResetLimit
			}

			// Normalisation and validation happen before anything is written.
			cfg.Trunk = strings.TrimSpace(cfg.Trunk)
			cfg.Context = strings.TrimSpace(cfg.Context)
			cfg.Exten = strings.TrimSpace(cfg.Exten)
			cfg.WebhookURL = strings.TrimSpace(cfg.WebhookURL)
			// The prefix ends up inside the dial string, so it is trimmed here
			// once instead of on every run.
			cfg.NumberPrefix = strings.TrimSpace(cfg.NumberPrefix)
			cfg.Originator = strings.TrimSpace(cfg.Originator)
			cfg.AMI.Host = strings.TrimSpace(cfg.AMI.Host)
			cfg.AMI.User = strings.TrimSpace(cfg.AMI.User)
			cfg.AMI.Secret = strings.TrimSpace(cfg.AMI.Secret)

			if cfg.Trunk == "" {
				return fmt.Errorf("--trunk is required (e.g. PJSIP/troncal_salida)")
			}
			if cfg.Context == "" {
				cfg.Context = setupDefaults().Context
			}
			if cfg.Exten == "" {
				cfg.Exten = setupDefaults().Exten
			}
			if cfg.CPS < 0 {
				return fmt.Errorf("--cps must be >= 0 (0 disables the limit)")
			}
			if cfg.MaxChannels <= 0 {
				return fmt.Errorf("--max-channels must be > 0")
			}
			if cfg.HookWorkers <= 0 {
				cfg.HookWorkers = setupDefaults().HookWorkers
			}
			if cfg.AMI.Host == "" {
				cfg.AMI.Host = setupDefaults().AMI.Host
			}
			if cfg.AMI.Port <= 0 {
				cfg.AMI.Port = setupDefaults().AMI.Port
			}
			if cfg.AMI.User == "" {
				cfg.AMI.User = setupDefaults().AMI.User
			}
			if cfg.DrainTimeout < 0 {
				return fmt.Errorf("--drain-timeout must be >= 0")
			}
			if cfg.CallTimeout < 0 {
				return fmt.Errorf("--call-timeout must be >= 0")
			}
			if cfg.MaxAttempts < 0 {
				return fmt.Errorf("--max-attempts must be >= 0 (0 disables retrying)")
			}
			if cfg.AutoResetLimit < 0 {
				return fmt.Errorf("--auto-reset-limit must be >= 0 (0 means no limit)")
			}
			// INTERESTED_1 and ANSWERED_NO_DTMF are terminal verdicts about the
			// callee, not failed attempts: retrying them would call somebody
			// who already said yes, or somebody who already picked up.
			for _, st := range cfg.RetryOutcomes {
				switch st {
				case store.StateInterested:
					return fmt.Errorf("INTERESTED_1 cannot be a retry outcome: those leads already pressed 1")
				case store.StateAnswered:
					return fmt.Errorf("ANSWERED_NO_DTMF cannot be a retry outcome: those callees already answered")
				case store.StatePending:
					return fmt.Errorf("PENDING cannot be a retry outcome: those leads are already queued")
				}
				for _, transient := range store.TransientStates {
					if st == transient {
						return fmt.Errorf("%s cannot be a retry outcome: it belongs to the AMI correlator", st)
					}
				}
			}
			if cfg.MaxAttempts > 0 && len(cfg.RetryOutcomes) == 0 {
				return fmt.Errorf("--max-attempts needs at least one --retry-outcomes state (e.g. --retry-outcomes BUSY,NO_ANSWER)")
			}

			out := cmd.OutOrStdout()
			if dryRun {
				fmt.Fprintln(out, "dry run: nothing written")
				printCampaignConfig(out, &cfg, "would be saved")
				return nil
			}

			// Warnings never block the write: a campaign without a caller id
			// still dials, and a campaign without a stored secret still runs
			// when $GOIVR_AMI_SECRET is set.
			// Written straight to stderr, not through the logger: with the
			// default level (error) a Warn would vanish, and these two are
			// configuration mistakes the operator has to see.
			errOut := cmd.ErrOrStderr()
			if cfg.Originator == "" {
				fmt.Fprintln(errOut, "warning: no --originator: calls are presented with Asterisk's default caller id (often Anonymous) and carriers may reject the INVITE with 401/407")
				fmt.Fprintln(errOut, `         hint: pass --originator <number> or '--originator "Name" <number>'`)
			}
			if cfg.AMI.Secret == "" {
				fmt.Fprintln(errOut, "warning: no --ami-secret stored: run will fall back to $GOIVR_AMI_SECRET")
				fmt.Fprintln(errOut, "         hint: pass --ami-secret to keep the secret in the database")
			}

			saved, err := st.UpsertCampaignConfig(ctx, &cfg)
			if err != nil {
				return err
			}
			// A live run is not going to pick this up by itself for the fields
			// that live in objects built at process start, so say which ones are
			// hot-reloadable and which ones need a new `run`.
			if live, err := otherLiveRun(ctx, st, saved.ID); err != nil {
				// The check is advisory: a failed heartbeat read must never
				// make `setup` refuse to store a configuration.
				fmt.Fprintf(errOut, "warning: could not check for a live run of campaign %s: %v\n", saved.Name, err)
			} else if live != nil {
				fmt.Fprintf(errOut,
					"note: campaign %s is being dialed right now by pid %d; the change is stored now, and pid %d applies it within %s\n",
					saved.Name, live.PID, live.PID, setupReloadInterval)
				fmt.Fprintf(errOut,
					"      reloadable in hot: --trunk --context --exten --number-prefix --originator --cps --max-channels --batch-size --call-timeout --drain-timeout --webhook --auto-reset --auto-reset-limit\n")
				fmt.Fprintf(errOut,
					"      requires a new `goivr run` (restart): %s\n", strings.Join(dialer.RestartOnlyFlags, " "))
			}
			action := "updated"
			if existing == nil {
				action = "created"
			}
			fmt.Fprintf(out, "campaign %s (id %d) %s\n", saved.Name, saved.ID, action)
			printCampaignConfig(out, saved, "")
			fmt.Fprintf(out, "\nnext step: goivr run --campaign %s\n", saved.Name)
			return nil
		},
	}

	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name; created when it does not exist")
	cmd.Flags().StringVar(&trunk, "trunk", "", "outbound trunk, e.g. PJSIP/troncal_salida")
	cmd.Flags().StringVar(&contextName, "context", "ivr-marca1", "dialplan context the answered call enters")
	cmd.Flags().StringVar(&exten, "exten", "s", "dialplan extension")
	cmd.Flags().StringVar(&webhookURL, "webhook", "", "URL that receives a POST for every lead that presses 1")
	cmd.Flags().Float64Var(&cps, "cps", 1, "maximum calls per second (0 disables the limit)")
	cmd.Flags().IntVar(&maxChannels, "max-channels", 10, "maximum simultaneous channels")
	cmd.Flags().StringVar(&numberPrefix, "number-prefix", "",
		`literal prepended to each phone when building the dial string, e.g. "69" for Vicidial's SIP/Concentratrunk3/69... route`)
	cmd.Flags().StringVar(&originator, "originator", "", "caller id presented on the calls, e.g. 5551234567")
	cmd.Flags().IntVar(&batchSize, "batch-size", 0, "leads claimed from SQLite per query (0 means 2x max-channels)")
	cmd.Flags().DurationVar(&drainTime, "drain-timeout", 60*time.Second, "how long to wait for active calls on shutdown")
	cmd.Flags().DurationVar(&callTime, "call-timeout", 120*time.Second, "close a call as FAILED when no final AMI event arrives within this window")
	cmd.Flags().IntVar(&workers, "webhook-workers", 4, "parallel webhook deliveries")
	cmd.Flags().StringVar(&amiHost, "ami-host", "127.0.0.1", "Asterisk manager host")
	cmd.Flags().IntVar(&amiPort, "ami-port", 5038, "Asterisk manager port")
	cmd.Flags().StringVar(&amiUser, "ami-user", "goivr", "Asterisk manager user")
	cmd.Flags().StringVar(&amiSecret, "ami-secret", os.Getenv("GOIVR_AMI_SECRET"),
		"Asterisk manager secret, stored in the database (defaults to $GOIVR_AMI_SECRET)")
	cmd.Flags().IntVar(&maxAttempts, "max-attempts", 0,
		"total attempts a lead may have; 0 disables retrying (the states to retry are set by --retry-outcomes)")
	cmd.Flags().StringVar(&retryOutcomes, "retry-outcomes", "BUSY,NO_ANSWER",
		"comma separated states a run start sends back to PENDING while attempts < --max-attempts")
	cmd.Flags().BoolVar(&autoReset, "auto-reset", true,
		"when a run exhausts its PENDING leads, recycle the ACTIVE lists back to PENDING and keep dialing")
	cmd.Flags().IntVar(&autoResetLimit, "auto-reset-limit", 0,
		"how many auto-reset passes one run may do (0 means no limit)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the configuration that would be stored and exit")

	return cmd
}

// printCampaignConfig renders the stored configuration. The AMI secret is never
// printed: only whether one is present.
func printCampaignConfig(out io.Writer, c *store.Campaign, header string) {
	batch := strconv.Itoa(c.BatchSize)
	if c.BatchSize <= 0 {
		batch = fmt.Sprintf("auto (%dx max-channels)", 2)
	}
	webhook := c.WebhookURL
	if webhook == "" {
		webhook = "(none: interested leads are queued but nothing is delivered)"
	}
	originator := c.Originator
	if originator == "" {
		originator = "(Asterisk default caller id)"
	}
	prefix := "none"
	if c.NumberPrefix != "" {
		prefix = c.NumberPrefix
	}
	if header != "" {
		fmt.Fprintf(out, "configuration %s:\n", header)
	}
	status := c.Status
	if status == "" {
		status = store.CampaignStatusActive
	}
	retry := store.FormatRetryOutcomes(c.RetryOutcomes)
	if retry == "" {
		retry = "none"
	}
	attempts := fmt.Sprintf("%d", c.MaxAttempts)
	if c.MaxAttempts <= 0 {
		attempts = "0 (retrying disabled)"
	}
	fmt.Fprintf(out, "  trunk:           %s\n", c.Trunk)
	fmt.Fprintf(out, "  status:          %s\n", status)
	fmt.Fprintf(out, "  context:         %s\n", c.Context)
	fmt.Fprintf(out, "  exten:           %s\n", c.Exten)
	fmt.Fprintf(out, "  cps:             %.2f\n", c.CPS)
	fmt.Fprintf(out, "  max-channels:    %d\n", c.MaxChannels)
	fmt.Fprintf(out, "  number-prefix:   %s\n", prefix)
	fmt.Fprintf(out, "  originator:      %s\n", originator)
	fmt.Fprintf(out, "  batch-size:      %s\n", batch)
	fmt.Fprintf(out, "  drain-timeout:   %s\n", c.DrainTimeout)
	fmt.Fprintf(out, "  call-timeout:    %s\n", c.CallTimeout)
	fmt.Fprintf(out, "  webhook:         %s\n", webhook)
	fmt.Fprintf(out, "  webhook-workers: %d\n", c.HookWorkers)
	fmt.Fprintf(out, "  ami:             %s@%s:%d secret=%s\n", c.AMI.User, c.AMI.Host, c.AMI.Port, maskSecret(c.AMI.Secret))
	fmt.Fprintf(out, "  max-attempts:    %s\n", attempts)
	fmt.Fprintf(out, "  retry-outcomes:  %s\n", retry)
	// The policy is printed in words, not as a 0/1 column, so a review of
	// `setup --dry-run` or `run` says what the run will do.
	autoReset := "on"
	if !c.AutoReset {
		autoReset = "off"
	}
	resetLimit := strconv.Itoa(c.AutoResetLimit)
	if c.AutoResetLimit <= 0 {
		resetLimit = "0 (no limit)"
	}
	fmt.Fprintf(out, "  auto-reset:      %s\n", autoReset)
	fmt.Fprintf(out, "  auto-reset-limit: %s\n", resetLimit)
	if c.ConfiguredAt != nil {
		fmt.Fprintf(out, "  configured-at:   %s\n", formatTime(*c.ConfiguredAt))
	}
}

// maskSecret replaces the stored AMI secret with a presence marker: the value
// never reaches the terminal, a log line or a shell history file.
func maskSecret(secret string) string {
	if strings.TrimSpace(secret) == "" {
		return "unset"
	}
	return "set"
}

// refIsCampaignID reports whether --campaign looks like a numeric primary key
// rather than a campaign name.
func refIsCampaignID(ref string) bool {
	_, err := strconv.ParseInt(ref, 10, 64)
	return err == nil
}

// campaignNameFor keeps the stored name when the campaign already exists, so
// `setup --campaign 3` updates campaign "promo" instead of renaming it to "3".
func campaignNameFor(ref string, existing *store.Campaign) string {
	if existing != nil {
		return existing.Name
	}
	return ref
}
