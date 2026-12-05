package cmd

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	htmpl "html/template"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spore-host/libs/catalog"
	"github.com/spore-host/spawn/internal/shellmin"
	"github.com/spore-host/spawn/pkg/accesstoken"
	spawnclient "github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/launcher"
	"github.com/spore-host/spawn/pkg/platform"
	"github.com/spore-host/spawn/pkg/sporedinstall"
)

// ── app command flags ────────────────────────────────────────────────────────

var (
	appLaunchName         string
	appLaunchInstanceType string
	appLaunchRegion       string
	appLaunchSpot         bool
	appLaunchTTL          string
	appLaunchIdleTimeout  string
	appLaunchNoOpen       bool     // --no-open: write session file but don't open browser
	appLaunchVersion      string   // --app-version: container image tag (#290)
	appLaunchImage        string   // --image: ad-hoc image binding, BYO (spore-host#392)
	appLaunchWebPort      int      // --web-port: launch --image as an ad-hoc web app on this port (#590)
	appLaunchHealthPath   string   // --health-path: HTTP readiness path for a web app (default "/")
	appLaunchWebArg       []string // --web-arg: extra args passed to a web app's container (repeatable)
	appLaunchNoWebAuth    bool     // --no-web-auth: disable the spored :443 proxy access token
	appCatalogPath        string   // --catalog: local overlay file path (spore-host#392)
)

// ── command tree ─────────────────────────────────────────────────────────────

var appGroupCmd = &cobra.Command{
	Use:   "app",
	Short: "Launch and manage catalog applications via NICE DCV",
	Long: `Launch streamable research applications in the cloud.

Each application is pre-configured with the right instance type, NICE DCV
for browser-based streaming, and an automatic stop when idle.

Apps you can launch depend on your account: public images are available to
everyone; private images appear only if your account can pull them. Bring your
own image with --image, or add bindings in ~/.spawn/catalog.yaml (--catalog).

Out of the box, code-server, jupyter, openrefine and desktop launch. The other
apps (paraview, chimerax, qgis, ...) are "recipe available": spore.host ships
the build recipe, and you supply the image you built with --image or a catalog
binding. 'spawn app list' shows which is which for your account.

Examples:
  spawn app list                       # show apps and whether each is launchable
  spawn app launch jupyter             # JupyterLab in the browser
  spawn app launch code-server --region us-west-2
  spawn app launch desktop --spot --ttl 4h
  # A recipe app, with the image you built from its recipe:
  spawn app launch paraview --image 123456789012.dkr.ecr.us-east-1.amazonaws.com/paraview:5.13.2`,
}

var appListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all streamable applications in the catalog",
	RunE:  runAppList,
}

var appLaunchCmd = &cobra.Command{
	Use:   "launch <app-name>",
	Short: "Launch a catalog application via NICE DCV",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppLaunch,
}

func init() {
	rootCmd.AddCommand(appGroupCmd)
	appGroupCmd.AddCommand(appListCmd, appLaunchCmd)

	appLaunchCmd.Flags().StringVar(&appLaunchName, "name", "", "Session name (default: <app>-<timestamp>)")
	appLaunchCmd.Flags().StringVar(&appLaunchInstanceType, "instance-type", "", "Override instance type (default: first catalog family + .xlarge)")
	appLaunchCmd.Flags().StringVar(&appLaunchRegion, "region", "", "AWS region (default: from AWS config)")
	appLaunchCmd.Flags().BoolVar(&appLaunchSpot, "spot", false, "Use Spot pricing")
	addAllowBlockPublicAccessFlag(appLaunchCmd)
	appLaunchCmd.Flags().StringVar(&appLaunchTTL, "ttl", appDefaultTTL, "Hard termination deadline (e.g. 4h, 8h, 1d). Always set: idle only stops the instance, so the TTL is what ends an abandoned session")
	appLaunchCmd.Flags().StringVar(&appLaunchIdleTimeout, "idle-timeout", "", "Stop when DCV has no clients for this duration (default: catalog default)")
	appLaunchCmd.Flags().BoolVar(&appLaunchNoOpen, "no-open", false, "Write session file but do not open browser automatically")
	appLaunchCmd.Flags().StringVar(&appLaunchVersion, "app-version", "", "App container image tag to launch (default: catalog default; see 'spawn app list')")
	appLaunchCmd.Flags().StringVar(&appLaunchImage, "image", "", "Launch a BYO container image for this app (overrides the catalog binding), e.g. 123456789012.dkr.ecr.us-east-1.amazonaws.com/paraview:5.13.2")
	appLaunchCmd.Flags().IntVar(&appLaunchWebPort, "web-port", 0, "Launch --image as a web-UI app served on this container port (e.g. 8080 for code-server, 8888 for Jupyter); spored fronts it with TLS on :443")
	appLaunchCmd.Flags().StringVar(&appLaunchHealthPath, "health-path", "", "HTTP path probed for web-app readiness (default \"/\")")
	appLaunchCmd.Flags().StringArrayVar(&appLaunchWebArg, "web-arg", nil, "Extra argument for a web app's container, repeatable (e.g. --web-arg=--bind-addr=0.0.0.0:8080)")
	appLaunchCmd.Flags().BoolVar(&appLaunchNoWebAuth, "no-web-auth", false, "Disable the spored :443 access-token gate for a web app (the app must provide its own auth)")

	// --catalog applies to both `list` and `launch`: it points the catalog at a
	// local overlay (BYO images, spore-host#392), applied before any catalog read.
	appGroupCmd.PersistentFlags().StringVar(&appCatalogPath, "catalog", "", "Local catalog overlay file (default: $SPAWN_CATALOG or ~/.spawn/catalog.yaml)")
	appGroupCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if appCatalogPath != "" {
			catalog.SetOverlayPath(appCatalogPath)
			catalog.Reload()
		}
		// Surface a malformed/missing overlay loudly but non-fatally — the embedded
		// catalog still works (the overlay is opt-in convenience, not required).
		if err := catalog.LoadError(); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  catalog overlay: %v (using built-in catalog)\n", err)
		}
		return nil
	}
}

// ── spawn app list ────────────────────────────────────────────────────────────

func runAppList(cmd *cobra.Command, args []string) error {
	// Per-account view (#392): an app is shown only if its image resolves for this
	// account — public always, private only if owned by the caller. Account lookup
	// is best-effort: with no creds it's "", which lists public apps only.
	callerAccount := ""
	if client, err := spawnclient.NewClient(context.Background()); err == nil {
		if acct, err := client.GetAccountID(context.Background()); err == nil {
			callerAccount = acct
		}
	}
	return writeAppList(os.Stdout, os.Stderr, appListRows(catalog.List(), callerAccount), getOutputFormat())
}

// writeAppList renders the list as JSON for -o json, else as the table. -o json
// used to print the table (#1153).
func writeAppList(out, errOut io.Writer, rows []appListRow, format string) error {
	if format == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	return renderAppListTable(out, errOut, rows)
}

// applyWebFlags applies --web-port and --health-path to entry and returns the
// launch kind. --web-port makes the launch a web app on that port; --health-path
// applies to any web app, a catalog one included, and is refused for any other
// kind. It used to be read only alongside --web-port and silently ignored
// otherwise (#1153).
func applyWebFlags(entry *catalog.AppEntry, webPort int, healthPath string) (string, error) {
	kind := entry.Kind()
	if webPort > 0 {
		kind = catalog.KindWeb
		entry.Port = webPort
	}
	if healthPath != "" {
		if kind != catalog.KindWeb {
			return "", fmt.Errorf("--health-path applies only to a web app, and %s is a %s app — pass --web-port with --image to launch it as one", entry.Name, kind)
		}
		entry.HealthPath = healthPath
	}
	return kind, nil
}

// appReconnectHint is the "Reconnect:" line printed once an app is ready. For a
// DCV session it is `spawn connect`, which reopens the session and starts the
// instance if it idle-stopped; it used to be `spawn app launch <app> --name
// <session>`, which never looks for an existing session and so launched a
// second instance (#1153). For a web app `spawn connect` opens an SSH shell,
// not the app, so the hint is the URL.
func appReconnectHint(isWeb bool, instanceID string) string {
	if isWeb {
		return fmt.Sprintf("   Reconnect: open the URL above until it expires (12h); for a fresh one: spawn app url %s\n\n", instanceID)
	}
	return fmt.Sprintf("   Reconnect: spawn connect %s\n\n", instanceID)
}

// appListRow is one app as `spawn app list` shows it to the caller's account.
type appListRow struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	GPU         bool     `json:"gpu"`
	Status      string   `json:"status"`            // "launchable" or "recipe"
	Version     string   `json:"version,omitempty"` // default image tag, launchable containerized apps only
	Versions    []string `json:"versions,omitempty"`
	Families    []string `json:"instance_families"`
}

// appListRows is the per-account view (#392): an app is listed only if its
// image resolves for this account. Pure.
func appListRows(all []catalog.AppEntry, callerAccount string) []appListRow {
	rows := []appListRow{}
	for _, app := range all {
		show, status := classifyForList(&app, callerAccount)
		if !show {
			continue // private image this account can't pull (#392)
		}
		r := appListRow{Name: app.Name, Description: app.Description, GPU: app.GPU, Status: status, Families: app.InstanceFamilies}
		if status != appStatusRecipe && app.Containerized() {
			r.Version = app.TagDefault
			r.Versions = app.TagsAvailable
		}
		rows = append(rows, r)
	}
	return rows
}

func renderAppListTable(out, errOut io.Writer, rows []appListRow) error {
	if len(rows) == 0 {
		fmt.Fprintln(errOut, "No applications available for this account.")
		return nil
	}
	w := newTableWriter(out)
	fmt.Fprintln(w, "NAME\tDESCRIPTION\tGPU\tSTATUS\tVERSION\tFAMILIES")
	recipes := 0
	for _, r := range rows {
		gpu := "no"
		if r.GPU {
			gpu = "yes"
		}
		// STATUS: "launchable" (image resolves / legacy command) vs "recipe"
		// (buildable definition — bake it, then bind via overlay or --image, #392).
		statusLabel := "launchable"
		version := "—"
		if r.Status == appStatusRecipe {
			statusLabel = "recipe available"
			recipes++
		} else if r.Version != "" {
			version = r.Version
			if len(r.Versions) > 1 {
				version += " (+)"
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.Description, gpu, statusLabel, version, strings.Join(r.Families, ", "))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if recipes > 0 {
		fmt.Fprintf(errOut, "\n%d app(s) are \"recipe available\": build the image (see docs/bring-your-own-app.md),\nthen bind it in ~/.spawn/catalog.yaml or launch with --image <ref>.\n", recipes)
	}
	return nil
}

// ── spawn app launch ──────────────────────────────────────────────────────────

// appDefaultTTL is the TTL `spawn app launch` sets when --ttl is not given
// (#1150). An app's idle action is a stop, so the session can be restarted;
// without a TTL an abandoned session stayed stopped, billing its EBS volume,
// with no deadline at all. 8h is a working day: nothing outlives it.
const appDefaultTTL = "8h"

// errAppTTLRequired refuses an app launch with an empty --ttl (`--ttl ""`).
// There is no --no-timeout for apps: a session that needs longer passes a
// longer --ttl, or runs `spawn extend`.
var errAppTTLRequired = errors.New("spawn app launch requires a TTL: an app only stops when idle, so the TTL is what terminates an abandoned session — pass --ttl with a duration such as 4h, 8h or 1d (default " + appDefaultTTL + ")")

func runAppLaunch(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	appArg := args[0]

	// 1. Resolve catalog entry
	entry, ok := catalog.Lookup(appArg)
	if !ok {
		adhoc, err := adhocWebEntry(appArg, appLaunchImage, appLaunchWebPort, appLaunchInstanceType)
		if err != nil {
			return err
		}
		entry = adhoc
	}

	fmt.Fprintf(os.Stderr, "Launching %s — %s\n", entry.Name, entry.Description)

	// Every app session has a TTL (#1150): the flag defaults to appDefaultTTL,
	// and an explicitly empty one is refused rather than launching a session
	// nothing ever terminates.
	if strings.TrimSpace(appLaunchTTL) == "" {
		return errAppTTLRequired
	}
	if !cmd.Flags().Changed("ttl") {
		fmt.Fprintf(os.Stderr, "TTL: %s (default; the instance is terminated then — override with --ttl, or extend later with 'spawn extend <instance> <duration>')\n", appLaunchTTL)
	}

	// Reject an unparseable --ttl or idle timeout (flag or catalog default)
	// before any AWS call, with the parser spored uses (#990).
	idleForCheck := appLaunchIdleTimeout
	if idleForCheck == "" {
		idleForCheck = entry.IdleTimeoutDefault
	}
	if err := (spawnclient.LaunchConfig{TTL: appLaunchTTL, IdleTimeout: idleForCheck}).ValidateDurations(); err != nil {
		return err
	}

	// 2. Create AWS client
	client, err := spawnclient.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("create AWS client: %w", err)
	}

	// 3. Resolve region
	region := appLaunchRegion
	if region == "" {
		// Use the client's configured region
		cfg, err := client.GetConfig(ctx)
		if err != nil || cfg.Region == "" {
			region = "us-east-1"
		} else {
			region = cfg.Region
		}
	}

	// 4. Pick instance type
	instanceType := appLaunchInstanceType
	if instanceType == "" {
		if len(entry.InstanceFamilies) == 0 {
			return fmt.Errorf("no instance families defined for %s in catalog", entry.Name)
		}
		instanceType = entry.InstanceFamilies[0] + ".xlarge"
		fmt.Fprintf(os.Stderr, "Instance type: %s (default; override with --instance-type)\n", instanceType)
	}

	// 4b. --image: ad-hoc BYO binding (spore-host#392). Rebinds this app to a
	// user-supplied image (e.g. their own private ECR) without a catalog/overlay
	// edit. The ref may include a tag (image:tag); a bare ref uses --app-version
	// or "latest". Sets visibility by inference so private ECR triggers auth.
	if appLaunchImage != "" {
		img, tag := byoImageTag(appLaunchImage, appLaunchVersion)
		entry.Image = img
		entry.Visibility = "" // re-infer from the new host
		// The image is the user's, so the catalog's tag list says nothing about
		// it: the one tag is what they asked for. A recipe entry has no
		// tag_default, so a bare ref used to fail "has no default image tag"
		// despite this comment (#1153).
		entry.TagDefault = tag
		entry.TagsAvailable = []string{tag}
	}

	// 4c. Launch kind (#590/#591): application (a single GUI app over a DCV
	// virtual session — the default), desktop (a bare Linux desktop over DCV, no
	// specific app), or web (an app that serves its own web UI on a port, fronted
	// by a TLS reverse proxy — no DCV). --web-port turns an --image launch into an
	// ad-hoc web app (BYO), overriding the catalog kind.
	kind, err := applyWebFlags(entry, appLaunchWebPort, appLaunchHealthPath)
	if err != nil {
		return err
	}
	if kind == catalog.KindWeb && entry.Port <= 0 {
		return fmt.Errorf("%s is a web app but no port is set — add `port:` to its catalog entry or pass --web-port <n>", entry.Name)
	}

	// VPC Block Public Access (#1691): before the key import, the instance
	// profile and the security group below, which a refusal at Launch would
	// leave behind. An app launches into the default VPC with a public IP.
	if err := preflightBlockPublicAccess(ctx, client, &spawnclient.LaunchConfig{Region: region, InstanceType: instanceType,
		AllowBlockPublicAccess: allowBlockPublicAccess, BlockPublicAccessRemedies: defaultVPCOnlyRemedies}, os.Stderr); err != nil {
		return err
	}

	// 5. Resolve image + base AMI (container catalog, #290).
	//
	// Container apps run a Docker image (entry.Image:tag) on the SSM-resolved base
	// AMI (#286/#389) — no per-app AMI. The image tag is the requested
	// --app-version validated against the catalog, or the default. A
	// not-yet-containerized app (no Image) launches via its legacy launch_command.
	// A desktop kind has no image/command — it runs a desktop environment
	// installed at boot, so it skips image resolution entirely (#591).
	imageTag := ""
	if kind != catalog.KindDesktop {
		if entry.Containerized() {
			imageTag, err = entry.ResolveTag(appLaunchVersion)
			if err != nil {
				return err // names the available versions
			}
		} else if appLaunchVersion != "" {
			return fmt.Errorf("--app-version is not supported for %s (not a containerized app)", entry.Name)
		} else {
			// No container image. This is the definition-only case (#392): the global
			// catalog may ship an app's hardware spec without an image (the user
			// supplies one). A bare legacy launch_command also lands here — it relied
			// on the retired baked-AMI model (#389) and can't launch now, so refuse
			// rather than spin a doomed instance (#592) that fails at session init.
			return fmt.Errorf("no image configured for %s — supply one with --image <ref>, or add a binding to ~/.spawn/catalog.yaml (see 'spawn app list')", entry.Name)
		}
	}

	// Launchability filter (#392): refuse a private image this account can't pull.
	if entry.Containerized() {
		callerAccount, _ := client.GetAccountID(ctx)
		if ok, reason := appResolvable(entry, callerAccount); !ok {
			return fmt.Errorf("cannot launch %s: %s — its image %q is not pullable from this account", entry.Name, reason, entry.Image)
		}
	}

	// Base AMI (spore-host#286/#389): an explicit per-region catalog pin wins
	// (advanced use — a custom pre-baked image); otherwise resolve the
	// AWS-maintained base via SSM — the GPU Deep Learning Base AMI (NVIDIA driver
	// preinstalled, present in every region) for a GPU instance type, or standard
	// AL2023 otherwise. There is no owned/shared spore base AMI: DCV is installed
	// at boot by the user-data (it's free on EC2 and self-licenses via S3), which
	// removes the per-region AMI table that was the source of #389.
	ami := ""
	if entry.BaseAMIs != nil {
		ami = entry.BaseAMIs[region]
	}
	if ami != "" {
		fmt.Fprintf(os.Stderr, "Base AMI: %s (pinned in catalog for %s)\n", ami, region)
	} else {
		ami, err = client.GetRecommendedAMI(ctx, region, instanceType)
		if err != nil {
			return fmt.Errorf("resolve base AMI for %s in %s: %w", instanceType, region, err)
		}
		fmt.Fprintf(os.Stderr, "Base AMI: %s (AWS AL2023 base, resolved via SSM; DCV installed at boot)\n", ami)
	}

	// 6. Session name
	sessionName := appLaunchName
	if sessionName == "" {
		sessionName = fmt.Sprintf("%s-%d", entry.Name, time.Now().Unix())
	}

	// 7. Idle timeout: flag > catalog default > none
	idleTimeout := appLaunchIdleTimeout
	if idleTimeout == "" && entry.IdleTimeoutDefault != "" {
		idleTimeout = entry.IdleTimeoutDefault
		fmt.Fprintf(os.Stderr, "Idle timeout: %s (from catalog; override with --idle-timeout)\n", idleTimeout)
	}

	// 8. SSH key pair — resolve local key and import to AWS if needed
	plat, err := platform.Detect()
	if err != nil {
		return fmt.Errorf("detect platform: %w", err)
	}
	keyName, err := setupSSHKey(ctx, client, region, ami, plat)
	if err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  SSH key setup failed: %v — launching without key (DCV only)\n", err)
		keyName = ""
	}

	// 9. IAM instance profile — spored needs EC2/tag permissions to write
	// spawn:ready-url, and the user data reads the account's wildcard TLS
	// certificate, which only the app role may (aws.AppRoleName).
	iamProfile := ""
	if p, err := client.SetupAppInstanceProfile(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  IAM role setup failed: %v — spored may not be able to write tags\n", err)
	} else {
		iamProfile = p
	}

	// 10. Security group: web apps expose :443 (the spored TLS reverse proxy);
	// DCV apps/desktops expose :8443 (the DCV server).
	vpcID, err := client.GetDefaultVPC(ctx, region)
	if err != nil {
		return fmt.Errorf("get default VPC: %w", err)
	}
	var sgID string
	if kind == catalog.KindWeb {
		sgID, err = client.CreateOrGetWebSecurityGroup(ctx, region, vpcID)
		if err != nil {
			return fmt.Errorf("create web security group: %w", err)
		}
		fmt.Fprintf(os.Stderr, "Security group: %s (spawn-web, port 443 open)\n", sgID)
	} else {
		sgID, err = client.CreateOrGetDCVSecurityGroup(ctx, region, vpcID)
		if err != nil {
			return fmt.Errorf("create DCV security group: %w", err)
		}
		fmt.Fprintf(os.Stderr, "Security group: %s (spawn-dcv, port 8443 open)\n", sgID)
	}

	// 11. Build user-data + the mode-specific launch fields. DCV kinds
	// (application/desktop) get a "console" DCV session; a web app gets no DCV
	// session and instead advertises its port so spored probes it + fronts it with
	// a TLS proxy (#590).
	var userData, dcvSessionID, appMode, readyHealthPath, webAuth string
	var readyPort int
	switch {
	case kind == catalog.KindWeb:
		image := entry.Image + ":" + imageTag
		private := entry.ImageVisibility() == catalog.VisibilityPrivate
		readyPort = entry.Port
		readyHealthPath = entry.HealthPath
		if readyHealthPath == "" {
			readyHealthPath = "/"
		}
		appMode = "web"
		webAuth = "token"
		if appLaunchNoWebAuth {
			webAuth = "none"
		}
		// Container run args: catalog Args + any --web-arg (e.g. --bind-addr 0.0.0.0:<port>).
		args := append(append([]string{}, entry.Args...), appLaunchWebArg...)
		fmt.Fprintf(os.Stderr, "Web app image: %s (%s) — port %d, proxy auth: %s\n", image, entry.ImageVisibility(), readyPort, webAuth)
		userData = buildWebUserData(image, readyPort, entry.GPU, private, region, args)
	case kind == catalog.KindDesktop:
		dcvSessionID = "console"
		fmt.Fprintf(os.Stderr, "Desktop session (bare Linux desktop, no application)\n")
		userData = buildDesktopDCVUserData(dcvSessionID)
	case entry.Containerized():
		dcvSessionID = "console"
		image := entry.Image + ":" + imageTag
		private := entry.ImageVisibility() == catalog.VisibilityPrivate
		fmt.Fprintf(os.Stderr, "App image: %s (%s)\n", image, entry.ImageVisibility())
		userData = buildContainerDCVUserData(image, entry.GPU, private, region, dcvSessionID)
	default:
		dcvSessionID = "console"
		userData = buildDCVUserData(entry.LaunchCommand, dcvSessionID)
	}

	// 14. Build LaunchConfig
	lc := spawnclient.LaunchConfig{
		Name:               sessionName,
		DNSName:            sessionName, // enables FQDN in ready-url → wildcard cert matches
		InstanceType:       instanceType,
		Region:             region,
		AMI:                ami,
		KeyName:            keyName,
		IamInstanceProfile: iamProfile,
		Spot:               appLaunchSpot,
		TTL:                appLaunchTTL,
		IdleTimeout:        idleTimeout,
		OnComplete:         "stop", // stop (not terminate) so session can be restarted
		SecurityGroupIDs:   []string{sgID},
		UserData:           userData,
		DCVSessionID:       dcvSessionID, // empty for a web app
		AppMode:            appMode,      // "web" for a web app; empty otherwise
		WebAuth:            webAuth,      // "token"/"none" for a web app; empty otherwise
		ReadyPort:          readyPort,
		ReadyHealthPath:    readyHealthPath,
		AppName:            entry.Name,
		// The GPU DLAMI base is larger than a bare AL2023 AMI and container app
		// images (ParaView, ChimeraX) are multi-GB. Request generous headroom; the
		// launch path floors this at the AMI's own snapshot size, so it can only
		// grow the root, never undershoot the DLAMI.
		RootVolumeSizeGiB: 100,
		// --allow-block-public-access (#1691): Launch refuses what VPC Block
		// Public Access blocks on every path. The remedies are this
		// command's (#1702): it has no --subnet-id or --no-public-ip.
		AllowBlockPublicAccess:    allowBlockPublicAccess,
		BlockPublicAccessRemedies: defaultVPCOnlyRemedies,
	}

	// 12. Launch
	fmt.Fprintf(os.Stderr, "Launching %s in %s...\n", instanceType, region)
	result, err := client.Launch(ctx, lc)
	if err != nil {
		return fmt.Errorf("launch failed: %w", err)
	}

	fmt.Fprintf(os.Stderr, "Instance: %s\n", result.InstanceID)

	// 13. Wait for public IP (EC2 often doesn't assign it before RunInstances returns)
	host := result.PublicIP
	if host == "" {
		// WaitForPublicIP rather than a hand-rolled loop (#752): it honours
		// ctx, and it does not sleep before the first check.
		fmt.Fprintf(os.Stderr, "Waiting for public IP...")
		ip, err := client.WaitForPublicIP(ctx, region, result.InstanceID, 90*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, " (no public IP assigned: %v)\n", err)
		} else {
			host = ip
			fmt.Fprintf(os.Stderr, " %s\n", host)
		}
	}

	// 14. Poll for readiness written by spored. For a DCV app/desktop this is
	// the DCV session handshake; for a web app it's the port-probe + TLS-proxy
	// handshake (#590). Ready = ready-status "ready". spored publishes no token:
	// once ready, this side mints one and registers its hash over SSM
	// (pkg/accesstoken), and builds the URL itself.
	dnsName := sessionName // spored will register a DNS name; fall back to IP
	authToken := ""
	ready := false
	isWeb := kind == catalog.KindWeb
	var scan dcvScanResult
	if entry.DCVEnabled || isWeb {
		if isWeb {
			fmt.Fprintf(os.Stderr, "Waiting for the web app")
		} else {
			fmt.Fprintf(os.Stderr, "Waiting for DCV session URL")
		}
		// Boot + user-data + app/DCV start + spored init takes ~3-4 minutes.
		// Poll for up to 5 minutes (60 × 5s).
		var lastStatus string
		for i := 0; i < 60; i++ {
			// select rather than a bare sleep, so a cancelled context ends the
			// poll instead of being ignored for the full five minutes (#752).
			select {
			case <-ctx.Done():
				fmt.Fprintf(os.Stderr, " cancelled\n")
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
			fmt.Fprintf(os.Stderr, ".")
			instances, err := client.ListInstances(ctx, region, "running")
			if err != nil {
				continue
			}
			scan = scanDCVReady(instances, result.InstanceID)
			if scan.dnsName != "" {
				dnsName = scan.dnsName
			}
			lastStatus = scan.status
			if scan.host != "" {
				host = scan.host
			}
			if scan.ready() {
				ready = true
				fmt.Fprintf(os.Stderr, " ready\n")
				break
			}
			// A NAMED terminal failure (spored recorded WHY) — stop polling and
			// report the specific cause instead of spinning to the generic timeout
			// (spawn#282). dcv-waiting / empty status keep polling.
			if dcvStatusTerminal(lastStatus) {
				fmt.Fprintf(os.Stderr, " failed\n")
				break
			}
		}
		if !ready {
			if isWeb && !dcvStatusTerminal(lastStatus) {
				fmt.Fprintf(os.Stderr, " (timed out waiting for the web app — inspect: spawn connect %s, then `docker ps` / /var/log/spored.log)\n", result.InstanceID)
			} else {
				fmt.Fprintf(os.Stderr, "%s\n", dcvFailureMessage(lastStatus, result.InstanceID))
			}
		}
	}
	tokenKind := accesstoken.KindDCV
	if isWeb {
		tokenKind = accesstoken.KindWeb
	}
	if ready {
		t, err := sessionToken(ctx, clientShellRunner(client), region, result.InstanceID, scan, tokenKind, accesstoken.DefaultTTL, os.Stderr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not register a session access token: %v\n   Retry with: spawn app url %s\n", err, result.InstanceID)
		}
		authToken = t
	}

	// 15w. Web app: no DCV session HTML — the app serves its own UI. Print/open
	// the URL (https://<fqdn>/ via the spored TLS proxy) directly.
	if isWeb {
		webURL := sessionURL(accesstoken.KindWeb, host, authToken, "")
		fmt.Fprintf(os.Stdout, "\n✅  %s is ready\n", entry.Name)
		fmt.Fprintf(os.Stdout, "   URL:       %s\n", webURL)
		fmt.Fprintf(os.Stdout, "   Instance:  %s\n", result.InstanceID)
		fmt.Fprintf(os.Stdout, "   TTL:       %s (then terminated; extend with: spawn extend %s 4h)\n", appLaunchTTL, result.InstanceID)
		fmt.Fprint(os.Stdout, appReconnectHint(true, result.InstanceID))
		if ready && !appLaunchNoOpen {
			if err := openBrowser(webURL); err != nil {
				fmt.Fprintf(os.Stderr, "⚠️  Could not open browser automatically: %v\n   Open manually: %s\n", err, webURL)
			}
		}
		return nil
	}

	// 15. Write session HTML file
	sessionFile, err := writeSessionHTML(result.InstanceID, sessionName, dnsName, host, entry.Name, entry.Description, instanceType, authToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Failed to write session file: %v\n", err)
	} else {
		fmt.Fprintf(os.Stdout, "\n✅  %s is ready\n", entry.Name)
		fmt.Fprintf(os.Stdout, "   Session: %s\n", sessionName)
		fmt.Fprintf(os.Stdout, "   File:    %s\n", sessionFile)
		fmt.Fprintf(os.Stdout, "   TTL:     %s (then terminated; extend with: spawn extend %s 4h)\n", appLaunchTTL, result.InstanceID)
		fmt.Fprint(os.Stdout, appReconnectHint(false, result.InstanceID))

		// 15. Open in browser
		if !appLaunchNoOpen {
			if err := openBrowser(sessionFile); err != nil {
				fmt.Fprintf(os.Stderr, "⚠️  Could not open browser automatically: %v\n", err)
				fmt.Fprintf(os.Stderr, "   Open manually: file://%s\n", sessionFile)
			}
		}
	}

	return nil
}

// ── helpers ───────────────────────────────────────────────────────────────────

// containerRunPath is where the per-launch container-run wrapper is installed.
// DCV invokes it as the session --init, so it runs in DCV's session environment.
const containerRunPath = "/usr/local/bin/spore-app-run"

// containerRunWrapper returns a shell script that runs the app container into the
// *DCV virtual session's* display (#263). DCV sets DISPLAY/XAUTHORITY in the
// --init process environment for the per-session Xdcv server — which is NOT host
// :0, the bug that made the first container launch fail with "Unable to open X
// display :0". The wrapper reads those at session-launch time and passes them
// into the container, bind-mounting the X socket dir and the xauth file. Pure, so
// it's unit-tested without Docker/EC2.
func containerRunWrapper(image string, gpu bool) string {
	gpuFlag := ""
	if gpu {
		gpuFlag = "--gpus all "
	}
	// $DISPLAY/$XAUTHORITY come from DCV's session env. Fall back to :0 only if
	// DCV didn't set DISPLAY (e.g. a console session). The xauth file is mounted
	// read-only at a fixed path so the container user (uid 1000) can authenticate.
	return fmt.Sprintf(`#!/bin/bash
# spore container app runner — executed by DCV as the session --init (#263).
# DCV exports DISPLAY/XAUTHORITY for the virtual session; pass them to the container.
set -u
DISP="${DISPLAY:-:0}"
XAUTH="${XAUTHORITY:-$HOME/.Xauthority}"
XAUTH_ARGS=""
if [ -f "$XAUTH" ]; then
  XAUTH_ARGS="-e XAUTHORITY=/tmp/.xauth -v $XAUTH:/tmp/.xauth:ro"
fi
exec /usr/bin/docker run --rm %s--network host \
  -e DISPLAY="$DISP" $XAUTH_ARGS \
  -v /tmp/.X11-unix:/tmp/.X11-unix \
  %s
`, gpuFlag, image)
}

// buildContainerDCVUserData builds user-data for a containerized app (#290): it
// pre-pulls the image, installs the session-display-aware run wrapper (#263), and
// starts a DCV session whose --init is that wrapper.
func buildContainerDCVUserData(image string, gpu, private bool, region, sessionID string) string {
	wrapper := containerRunWrapper(image, gpu)
	// For a private-ECR image, authenticate the Docker client with the instance
	// role before pulling (spore-host#392). Public images skip this (anonymous
	// pull). Cross-account private images additionally need the repo policy to
	// grant this account — if that's missing the pull fails with a clear error.
	login := ""
	if private {
		login = fmt.Sprintf(`echo 'Authenticating to private ECR (%s)...'
aws ecr get-login-password --region %s | /usr/bin/docker login --username AWS --password-stdin %s 2>&1 || echo 'WARNING: ECR login failed; private pull will fail'
`, region, region, ecrRegistryHost(image))
	}
	// preCreate runs in the user-data (root) before create-session: (optionally
	// log in to ECR), pull the image, and install the wrapper DCV invokes as --init.
	preCreate := fmt.Sprintf(`%secho 'Pre-pulling %s...'
/usr/bin/docker pull %s || echo 'WARNING: docker pull failed; session init will retry the run'
cat > %s <<'EOFAPPRUN'
%sEOFAPPRUN
chmod +x %s
`, login, image, image, containerRunPath, wrapper, containerRunPath)
	return buildDCVUserDataWithInit(containerRunPath, sessionID, preCreate, image)
}

// buildDCVUserData returns a base64-encoded user-data script that starts DCV and creates a session.
func buildDCVUserData(launchCommand, sessionID string) string {
	return buildDCVUserDataWithInit(launchCommand, sessionID, "", launchCommand)
}

// buildWebUserData builds user-data for a web-UI app (#590): no DCV. It downloads
// the wildcard TLS cert for spored's :443 reverse proxy, pulls the container and
// runs it publishing its HTTP port on localhost, and installs spored — which
// probes the port, starts the TLS proxy, and writes spawn:ready-url. Pure, so
// it's unit-tested.
func buildWebUserData(image string, port int, gpu, private bool, region string, args []string) string {
	gpuFlag := ""
	if gpu {
		gpuFlag = "--gpus all "
	}
	// Shell-quote the container args (appended after the image, overriding CMD),
	// e.g. --bind-addr 0.0.0.0:8080 --auth none.
	argStr := ""
	if len(args) > 0 {
		argStr = " " + shellQuoteArgs(args)
	}
	login := ""
	if private {
		login = fmt.Sprintf(`echo 'Authenticating to private ECR (%s)...'
aws ecr get-login-password --region %s | /usr/bin/docker login --username AWS --password-stdin %s 2>&1 || echo 'WARNING: ECR login failed; private pull will fail'
`, region, region, ecrRegistryHost(image))
	}
	script := fmt.Sprintf(`#!/bin/bash
set -e

REGION=$(curl -sf -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token | xargs -I{} curl -sf -H 'X-aws-ec2-metadata-token: {}' http://169.254.169.254/latest/meta-data/placement/region 2>/dev/null || echo us-east-1)
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
# __SPORED_INSTALLER__

# Update spored from S3, verified. This block previously did a bare curl, chmod
# +x and an "mv ... || true" — no checksum, no signature, and the install failing
# swallowed — while installing a root daemon on every app launch
# (GHSA-3x4q-99gh-fxhx, #819). It now uses the same fail-closed installer as the
# normal boot path. On failure the AMI's existing spored stays in place, which is
# a real fallback; running an unverified download is not.
if ! spore_install_spored_from_buckets "spored-linux-${ARCH}" \
      "https://spawn-binaries-${REGION}.s3.${REGION}.amazonaws.com" \
      "https://spawn-binaries-us-east-1.s3.us-east-1.amazonaws.com"; then
  echo "WARNING: could not install a verified spored; keeping the version baked into the AMI"
fi

# Wildcard TLS cert for spored's :443 reverse proxy (same spawn-certs source as DCV).
mkdir -p /etc/spore/webproxy
ACCOUNT_ID=$(curl -sf -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token | xargs -I{} curl -sf -H 'X-aws-ec2-metadata-token: {}' http://169.254.169.254/latest/dynamic/instance-identity/document | python3 -c "import sys,json; print(json.load(sys.stdin)['accountId'])" 2>/dev/null || echo "")
if [ -n "$ACCOUNT_ID" ]; then
  ACCOUNT_B36=$(python3 -c "import sys; n=int('$ACCOUNT_ID'); r=''; n=n if n else 0
while n: n,d=divmod(n,36); r=chr(48+d if d<10 else 87+d)+r
print(r or '0')" 2>/dev/null || echo "")
  if [ -n "$ACCOUNT_B36" ]; then
    CERT_BUCKET="spawn-certs-${REGION}"
    aws s3 cp --region "$REGION" "s3://${CERT_BUCKET}/${ACCOUNT_B36}/cert.pem" /etc/spore/webproxy/cert.pem 2>/dev/null && \
    aws s3 cp --region "$REGION" "s3://${CERT_BUCKET}/${ACCOUNT_B36}/key.pem"  /etc/spore/webproxy/key.pem 2>/dev/null && \
    chmod 600 /etc/spore/webproxy/key.pem && \
    echo "TLS cert installed for *.${ACCOUNT_B36}.spore.host" || \
    echo "WARNING: TLS cert not available — spored web proxy will not start"
  fi
fi

# spored systemd unit (lifecycle + web-ready handshake + :443 TLS reverse proxy).
cat > /etc/systemd/system/spored.service <<'EOFSPORED'
[Unit]
Description=Spawn Agent - Instance self-monitoring
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=SPORE_DNS_SIGV4=1
ExecStart=/usr/local/bin/spored
Restart=on-failure
RestartSec=10
TimeoutStopSec=30
StandardOutput=journal
StandardError=journal
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOFSPORED
spore_selinux_relabel /etc/systemd/system/spored.service
systemctl daemon-reload
systemctl enable spored
systemctl start spored
echo "spored started via systemd"

# Ensure Docker. The standard AL2023 base (CPU web apps) has no Docker; the GPU
# DLAMI does. Idempotent — install only if absent, then start it.
if ! command -v docker >/dev/null 2>&1; then
  echo 'Installing Docker...'
  dnf install -y docker >/dev/null 2>&1 || echo 'WARNING: docker install failed'
fi
systemctl enable --now docker >/dev/null 2>&1 || true

%secho 'Pulling %s...'
docker pull %s || echo 'WARNING: docker pull failed'
echo 'Starting web app container on 127.0.0.1:%d...'
docker run -d --restart unless-stopped %s-p 127.0.0.1:%d:%d %s%s || echo 'WARNING: docker run failed'
echo "web app container started"
`, login, image, image, port, gpuFlag, port, port, image, argStr)
	return base64.StdEncoding.EncodeToString([]byte(spliceSporedInstaller(script, true)))
}

// desktopInitPath is where the desktop-session launcher is installed; DCV runs
// it as the session --init, so it populates the virtual session's display.
const desktopInitPath = "/usr/local/bin/spore-desktop-init"

// buildDesktopDCVUserData builds user-data for a bare desktop session (#591): a
// full Linux desktop in the DCV virtual session instead of a single-app kiosk —
// "open a terminal and run anything". No container, no application. It installs
// a desktop environment at boot (in the pre-create step) and runs it as the DCV
// session --init, with a bare window-manager + terminal fallback so the session
// is always usable even if the full desktop install fails. Reuses the shared DCV
// user-data core (DCV install, cert, spored, create-session).
func buildDesktopDCVUserData(sessionID string) string {
	preCreate := fmt.Sprintf(`echo 'Installing desktop environment...'
# GNOME is the AWS-documented AL2023 desktop; always add a minimal WM + terminal
# as a fallback so the session is usable regardless.
dnf groupinstall -y "Desktop" >/dev/null 2>&1 || dnf install -y gnome-session gnome-terminal >/dev/null 2>&1 || echo 'WARNING: GNOME install failed'
dnf install -y xterm metacity >/dev/null 2>&1 || true
cat > %s <<'EOFDESK'
#!/bin/bash
# spore desktop session init (#591). Prefer a full GNOME desktop on X11; fall
# back to a bare window manager + terminal so the session always comes up.
export XDG_SESSION_TYPE=x11
export GDK_BACKEND=x11
if command -v gnome-session >/dev/null 2>&1; then
  exec dbus-run-session -- gnome-session
fi
command -v metacity >/dev/null 2>&1 && metacity &
exec xterm -maximized
EOFDESK
chmod +x %s
`, desktopInitPath, desktopInitPath)
	return buildDCVUserDataWithInit(desktopInitPath, sessionID, preCreate, "desktop")
}

// Amazon DCV version installed at boot. The CloudFront layout is
// <majorMinor>/Servers/nice-dcv-<version>-amzn2023-<arch>.tgz. Bump both together.
//
// The pins below (#1620) are the tarballs' sha256s for dcvPinVersion and the
// primary fingerprints of the DCV signing key (NICE-GPG-KEY, sorted, space-
// separated). They are written by .github/workflows/installer-pins.yml
// through scripts/installerpin, never by hand: it downloads the key and both
// tarballs, requires every RPM inside to verify against that key, and opens a
// PR. Empty until its first run, and while empty the boot installs as before
// (key import and rpm -K only). Once set, the boot installs nothing unless the
// key's fingerprints and the tarball's sha256 are the pinned ones. Bumping
// dcvVersion without them fails TestInstallerPinsAreWellFormed until the
// workflow re-pins.
const (
	dcvVersion           = "2025.0-20103"
	dcvVersionMajorMinor = "2025.0"

	dcvPinVersion       = "2025.0-20103"
	dcvTGZSHA256x86_64  = "d98eb986f3b547af22a7732ca26cb6541c3842b9ed57218f503c9acc3b29e7e2"
	dcvTGZSHA256aarch64 = "8c9d29b41ee5f9fdfced4ae257c8e6444298a61da62beb2a38add1783c2e3858"
	dcvKeyFingerprints  = "5B9EEBC864449701F6CE566A11B5C70A170C6114"
)

const dcvOrigin = "https://d1uj6qtbmh3dt5.cloudfront.net"

// dcvPins is the pinned DCV artifacts (#1620); the zero value is "not pinned".
type dcvPins struct {
	version, sha256x8664, sha256aarch64, keyFingerprints string
}

func currentDCVPins() dcvPins {
	return dcvPins{dcvPinVersion, dcvTGZSHA256x86_64, dcvTGZSHA256aarch64, dcvKeyFingerprints}
}

func (p dcvPins) set() bool {
	return p.version != "" && p.sha256x8664 != "" && p.sha256aarch64 != "" && p.keyFingerprints != ""
}

// dcvInstallBlock returns an idempotent bash snippet that installs the Amazon DCV
// server on an AL2023 base at boot (spore-host#286/#389). The AWS GPU DLAMI base
// ships the NVIDIA driver but not DCV; DCV is free on EC2 and self-licenses via
// the regional S3 endpoint, so there is no owned/shared "DCV base AMI" to
// maintain. If `dcv` is already present (e.g. a pinned pre-baked image), the
// install is skipped. Uses indexed verbs so the version appears in several
// places without repeating args; the caller injects the result as one %s, so no
// bash '%' expansion leaks into the outer Sprintf template.
func dcvInstallBlock() string { return dcvInstallBlockWith(currentDCVPins()) }

// dcvInstallBlockWith is dcvInstallBlock for the given pins, so the pinned
// path is tested before the workflow has pinned anything.
func dcvInstallBlockWith(p dcvPins) string {
	pinVars, keyCheck, tgzCheck := "", "", ""
	if p.set() {
		pinVars = fmt.Sprintf(`  # Pinned by .github/workflows/installer-pins.yml (#1620).
  DCV_KEY_FPRS='%s'
  case "${DCV_MACHINE}" in
    x86_64) DCV_TGZ_SHA256='%s' ;;
    aarch64) DCV_TGZ_SHA256='%s' ;;
    *) DCV_TGZ_SHA256='' ;;
  esac
`, p.keyFingerprints, p.sha256x8664, p.sha256aarch64)
		keyCheck = `  elif [ "$(gpg --batch --show-keys --with-colons /tmp/dcv-key.asc 2>/dev/null | awk -F: '$1 == "pub" { p = 1; next } p && $1 == "fpr" { print $10; p = 0 }' | sort | paste -sd ' ' -)" != "${DCV_KEY_FPRS}" ]; then
    echo "WARNING: the Amazon DCV signing key is not the pinned one (${DCV_KEY_FPRS}); not installing DCV — the DCV session will not start"
`
		tgzCheck = `  elif [ -z "${DCV_TGZ_SHA256}" ] || ! printf '%s  /tmp/dcv.tgz\n' "${DCV_TGZ_SHA256}" | sha256sum -c --status -; then
    echo "WARNING: ${DCV_TGZ} is not the pinned sha256 (${DCV_TGZ_SHA256:-none for ${DCV_MACHINE}}); not installing it — the DCV session will not start"
`
	}
	return fmt.Sprintf(`# Install Amazon DCV if not already present (spore-host#286/#389). The AWS GPU
# DLAMI base has the NVIDIA driver but no DCV. DCV is free on EC2 (self-licenses
# via S3). Idempotent — a pre-baked base with DCV already installed skips this.
if ! command -v dcv >/dev/null 2>&1; then
  DCV_MACHINE=$(uname -m)
  echo "Installing Amazon DCV %[1]s for AL2023/${DCV_MACHINE}..."
  # GL/X libs DCV virtual sessions render against (NVIDIA GL comes via nice-dcv-gl).
  dnf install -y mesa-dri-drivers mesa-libGL glx-utils xterm >/dev/null 2>&1 || true
  DCV_TGZ="nice-dcv-%[1]s-amzn2023-${DCV_MACHINE}.tgz"
%[4]s  # The packages run as root, so they install only once their signatures
  # verify against Amazon's DCV key (#1598): the key import, and every RPM's
  # rpm -K, must succeed, and dnf checks them again; any failure installs
  # nothing. The import used to be "|| true" and dnf does not check a local
  # package by default, so a tampered tarball would have installed. Once
  # pinned (#1620), the key's fingerprints and the tarball's sha256 must also
  # be the pinned ones.
  if ! curl -fsSL %[3]s/NICE-GPG-KEY -o /tmp/dcv-key.asc; then
    echo "WARNING: could not download the Amazon DCV signing key; not installing DCV unverified — the DCV session will not start"
%[5]s  elif ! rpm --import /tmp/dcv-key.asc >/dev/null 2>&1; then
    echo "WARNING: could not import the Amazon DCV signing key; not installing DCV unverified — the DCV session will not start"
  elif ! curl -fsSL "%[3]s/%[2]s/Servers/${DCV_TGZ}" -o /tmp/dcv.tgz; then
    echo "WARNING: could not download Amazon DCV %[1]s — the DCV session will not start"
%[6]s  else
    mkdir -p /tmp/dcv && tar -xzf /tmp/dcv.tgz -C /tmp/dcv --strip-components=1
    DCV_SIGS=$(rpm -K /tmp/dcv/*.rpm 2>&1) || DCV_SIGS="${DCV_SIGS}
rpm -K failed"
    if printf '%%s\n' "$DCV_SIGS" | grep -qv 'digests signatures OK$'; then
      echo "WARNING: Amazon DCV packages failed signature verification; not installing them — the DCV session will not start"
      printf '%%s\n' "$DCV_SIGS"
    else
      # nice-dcv-server = the server; nice-xdcv = virtual-session X server;
      # nice-dcv-gl = GPU-accelerated OpenGL in virtual sessions (x86_64 only).
      dnf install -y --setopt=localpkg_gpgcheck=1 /tmp/dcv/nice-dcv-server-*.rpm /tmp/dcv/nice-xdcv-*.rpm >/dev/null 2>&1 || echo "WARNING: DCV server install failed"
      if [ "${DCV_MACHINE}" = "x86_64" ]; then
        dnf install -y --setopt=localpkg_gpgcheck=1 /tmp/dcv/nice-dcv-gl-*.rpm >/dev/null 2>&1 || echo "WARNING: nice-dcv-gl install failed (GPU GL may be unavailable)"
      fi
      systemctl enable dcvserver >/dev/null 2>&1 || true
    fi
  fi
  rm -rf /tmp/dcv /tmp/dcv.tgz /tmp/dcv-key.asc
fi
`, dcvVersion, dcvVersionMajorMinor, dcvOrigin, pinVars, keyCheck, tgzCheck)
}

// buildDCVUserDataWithInit is the shared user-data core: update spored, install
// the DCV TLS cert, start spored + dcvserver, optionally run preCreate (e.g. a
// container pre-pull), then create the DCV session with initCommand as its
// --init. label is a human string echoed for logging. Returns base64 user-data.
func buildDCVUserDataWithInit(initCommand, sessionID, preCreate, label string) string {
	script := fmt.Sprintf(`#!/bin/bash
set -e

# Detect region and architecture
REGION=$(curl -sf -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token | xargs -I{} curl -sf -H 'X-aws-ec2-metadata-token: {}' http://169.254.169.254/latest/meta-data/placement/region 2>/dev/null || echo us-east-1)
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
# __SPORED_INSTALLER__

# Update spored from S3, verified. This block previously did a bare curl, chmod
# +x and an "mv ... || true" — no checksum, no signature, and the install failing
# swallowed — while installing a root daemon on every app launch
# (GHSA-3x4q-99gh-fxhx, #819). It now uses the same fail-closed installer as the
# normal boot path. On failure the AMI's existing spored stays in place, which is
# a real fallback; running an unverified download is not.
if ! spore_install_spored_from_buckets "spored-linux-${ARCH}" \
      "https://spawn-binaries-${REGION}.s3.${REGION}.amazonaws.com" \
      "https://spawn-binaries-us-east-1.s3.us-east-1.amazonaws.com"; then
  echo "WARNING: could not install a verified spored; keeping the version baked into the AMI"
fi

%s
# Install wildcard TLS cert for DCV before dcvserver starts (avoids restart race).
# Cert is under s3://spawn-certs-<region>/<account-base36>/{cert,key}.pem
ACCOUNT_ID=$(curl -sf -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token | xargs -I{} curl -sf -H 'X-aws-ec2-metadata-token: {}' http://169.254.169.254/latest/dynamic/instance-identity/document | python3 -c "import sys,json; print(json.load(sys.stdin)['accountId'])" 2>/dev/null || echo "")
if [ -n "$ACCOUNT_ID" ]; then
  ACCOUNT_B36=$(python3 -c "import sys; n=int('$ACCOUNT_ID'); r=''; n=n if n else 0
while n: n,d=divmod(n,36); r=chr(48+d if d<10 else 87+d)+r
print(r or '0')" 2>/dev/null || echo "")
  if [ -n "$ACCOUNT_B36" ]; then
    CERT_BUCKET="spawn-certs-${REGION}"
    DCV_CERT_DIR="/var/lib/dcv/.config/NICE/dcv/private"
    aws s3 cp --region "$REGION" "s3://${CERT_BUCKET}/${ACCOUNT_B36}/cert.pem" "${DCV_CERT_DIR}/dcv.pem" 2>/dev/null && \
    aws s3 cp --region "$REGION" "s3://${CERT_BUCKET}/${ACCOUNT_B36}/key.pem"  "${DCV_CERT_DIR}/dcv.key" 2>/dev/null && \
    chown dcv:dcv "${DCV_CERT_DIR}/dcv.pem" "${DCV_CERT_DIR}/dcv.key" && \
    chmod 600 "${DCV_CERT_DIR}/dcv.pem" "${DCV_CERT_DIR}/dcv.key" && \
    systemctl restart dcvserver && sleep 5 && \
    echo "DCV TLS cert installed for *.${ACCOUNT_B36}.spore.host" || \
    echo "DCV TLS cert not available — using self-signed"
  fi
fi

# Start spored (lifecycle daemon — provides DCV token verifier on :8444, idle
# detection, DNS). Install a systemd unit instead of 'spored monitor': that
# subcommand was removed (current spored runs as bare 'spored'), so the old
# nohup line exited immediately and the token verifier never came up (#264).
# Mirrors the canonical unit in pkg/launcher/bootstrap.go. Must be up before DCV
# so the :8444 verifier is listening when DCV initializes.
cat > /etc/systemd/system/spored.service <<'EOFSPORED'
[Unit]
Description=Spawn Agent - Instance self-monitoring
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=SPORE_DNS_SIGV4=1
ExecStart=/usr/local/bin/spored
Restart=on-failure
RestartSec=10
TimeoutStopSec=30
StandardOutput=journal
StandardError=journal
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOFSPORED
spore_selinux_relabel /etc/systemd/system/spored.service
systemctl daemon-reload
systemctl enable spored
systemctl start spored
echo "spored started via systemd"

# Start NICE DCV server (cert already configured above)
systemctl enable dcvserver
systemctl start dcvserver

# Wait for DCV to initialize
sleep 15

# dcvserver auto-creates a console session on start (owner: dcv). Close it so we
# can create one with the correct owner (ec2-user) and init command (the application).
dcv close-session console 2>/dev/null || true
sleep 2

# App-specific preparation (e.g. container image pre-pull) before the session starts.
%s
# Create application streaming session owned by ec2-user with the app as init
dcv create-session \
    --type virtual \
    --name %s \
    --owner ec2-user \
    --init %q \
    %s 2>/dev/null || true

echo "DCV session '%s' created for: %s"
`, dcvInstallBlock(), preCreate, sessionID, initCommand, sessionID, sessionID, label)
	return base64.StdEncoding.EncodeToString([]byte(spliceSporedInstaller(script, false)))
}

// getSessionsDir returns the path to ~/.spawn/sessions/, creating it if necessary.
//
// 0700, with ~/.spawn: session files carry access tokens (#1593). A page an
// older spawn wrote 0644 is tightened to 0600 here too.
func getSessionsDir() (string, error) {
	dir, err := spawnHomeSubdir("sessions")
	if err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".html") {
				tightenToOwnerOnly(filepath.Join(dir, e.Name()))
			}
		}
	}
	return dir, nil
}

// findSessionFile scans the sessions directory for an HTML file containing instanceID.
// Returns the file path if found, empty string otherwise.
func findSessionFile(dir, instanceID string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".html") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), instanceID) {
			return path
		}
	}
	return ""
}

// writeSessionHTML writes the DCV session HTML file to ~/.spawn/sessions/ and returns the path.
func writeSessionHTML(instanceID, sessionName, dnsName, publicIP, appName, appDesc, instanceType, authToken string) (string, error) {
	dir, err := getSessionsDir()
	if err != nil {
		return "", err
	}

	// Generate a short random session ID for the file name and tab title
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	shortID := hex.EncodeToString(b)

	host := dnsName
	if publicIP != "" {
		host = publicIP
	}

	data := sessionHTMLData{
		SessionID:    shortID,
		InstanceID:   instanceID,
		AppName:      appName,
		AppDesc:      appDesc,
		InstanceType: instanceType,
		Host:         host,
		DCVPort:      8443,
		LaunchedAt:   time.Now().Format("2006-01-02 15:04 UTC"),
		AuthToken:    authToken,
	}

	tmpl, err := htmpl.New("session").Parse(sessionHTMLTemplate)
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}

	path := filepath.Join(dir, fmt.Sprintf("%s-%s.html", appName, shortID))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // carries the session token
	if err != nil {
		return "", fmt.Errorf("create session file: %w", err)
	}
	defer f.Close()

	if err := tmpl.Execute(f, data); err != nil {
		return "", fmt.Errorf("write session file: %w", err)
	}

	return path, nil
}

type sessionHTMLData struct {
	SessionID    string
	InstanceID   string
	AppName      string
	AppDesc      string
	InstanceType string
	Host         string
	DCVPort      int
	LaunchedAt   string
	AuthToken    string // session access token this spawn registered (pkg/accesstoken); "" when none
}

// openBrowser opens a file or URL in the default browser.
func openBrowser(path string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", path)
	case "linux":
		cmd = exec.Command("xdg-open", path)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", path)
	default:
		return fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	return cmd.Start()
}

// ── session HTML template ─────────────────────────────────────────────────────

// sessionHTMLTemplate is the DCV session launcher page.
// When the instance is reachable: probes DCV, then redirects to DCV's own web client
// with the auth token — DCV's built-in UI handles the connection (no SDK/mixed-content issues).
// When the instance is stopped (idle/TTL): shows "session paused" with a Restart button.
// Title format "spore:<id> — <app> (<instanceID>)" enables tab reuse by spawn connect.
var sessionHTMLTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>spore:{{.SessionID}} — {{.AppName}} ({{.InstanceID}})</title>
  <style>
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif;
           background: #0f0f0f; color: #e0e0e0; height: 100vh;
           display: flex; flex-direction: column; align-items: center; justify-content: center; }
    .spinner { width: 48px; height: 48px; border: 4px solid #333;
               border-top: 4px solid #42d4d4; border-radius: 50%;
               animation: spin 1s linear infinite; margin-bottom: 1.5rem; }
    @keyframes spin { to { transform: rotate(360deg); } }
    h2 { font-size: 1.4rem; font-weight: 600; margin-bottom: 0.5rem; }
    p  { color: #888; font-size: 0.9rem; margin-bottom: 1.5rem; }
    .btn { background: #4059e5; color: #fff; border: none; padding: 0.65rem 1.4rem;
           border-radius: 8px; font-size: 0.9rem; font-weight: 600;
           cursor: pointer; text-decoration: none; display: inline-block; }
    .btn:hover { opacity: 0.85; }
    footer { position: fixed; bottom: 0; left: 0; right: 0; padding: 0.4rem 1rem;
             background: rgba(0,0,0,0.6); font-size: 0.75rem; color: #555;
             display: flex; justify-content: space-between; }
  </style>
</head>
<body>
  <div class="spinner" id="spinner"></div>
  <h2 id="title">Connecting to {{.AppName}}…</h2>
  <p id="msg">Checking session at {{.Host}}:{{.DCVPort}}</p>
  <a class="btn" id="action-btn" href="#" style="display:none"></a>

  <footer>
    <span>spore:{{.SessionID}} — {{.AppName}} ({{.InstanceType}}) — launched {{.LaunchedAt}}</span>
    <span>Instance: {{.InstanceID}}</span>
  </footer>

  <script>
  const DCV_HOST  = '{{.Host}}';
  const DCV_PORT  = {{.DCVPort}};
  const AUTH_TOKEN = '{{.AuthToken}}';
  const APP_NAME  = '{{.AppName}}';
  const dcvBase   = 'https://' + DCV_HOST + ':' + DCV_PORT;
  // DCV: sessionId in URL hash (#console), authToken in page query string
  // CSS injected into DCV index.html handles viewport filling
  const dcvURL    = dcvBase + '/?' + (AUTH_TOKEN ? 'authToken=' + AUTH_TOKEN + '&' : '') + 'fullscreen=true#console';

  function showPaused(reason) {
    document.getElementById('spinner').style.display = 'none';
    document.getElementById('title').textContent = 'Session paused';
    document.getElementById('msg').textContent = reason || '{{.AppName}} was stopped due to inactivity.';
    const btn = document.getElementById('action-btn');
    // A page cannot start the instance: no URL-scheme handler is registered
    // (#1153). Say which command does, then wait for it to come back.
    document.getElementById('msg').textContent += ' To start it again, run in a terminal: spawn connect {{.InstanceID}}';
    btn.textContent = 'Connect when it is back';
    btn.style.display = 'inline-block';
    btn.onclick = (e) => {
      e.preventDefault();
      btn.textContent = 'Waiting…';
      btn.style.opacity = '0.6';
      document.getElementById('msg').textContent = 'Waiting for {{.AppName}} (run: spawn connect {{.InstanceID}})…';
      document.getElementById('spinner').style.display = 'block';
      document.getElementById('title').textContent = 'Waiting for the session';
      pollAndConnect();
    };
  }

  // When AUTH_TOKEN is set, spored confirmed DCV is ready — redirect immediately.
  // When reconnecting (no token), probe first to detect if the instance is still up.
  if (AUTH_TOKEN) {
    window.location.href = dcvURL;
  } else {
    tryConnect();
  }

  async function tryConnect() {
    try {
      await fetch(dcvBase + '/favicon.ico', { mode: 'no-cors', signal: AbortSignal.timeout(8000) });
      window.location.href = dcvURL;
    } catch (_) {
      showPaused('{{.AppName}} is not running. Start it again to open a new session.');
    }
  }

  async function pollAndConnect() {
    for (let i = 0; i < 36; i++) {
      try {
        await fetch(dcvBase + '/favicon.ico', { mode: 'no-cors', signal: AbortSignal.timeout(8000) });
        window.location.href = dcvURL;
        return;
      } catch (_) {
        document.getElementById('msg').textContent =
          'Waiting for {{.AppName}} to start… (' + (i+1) + ' of 36)';
        await new Promise(r => setTimeout(r, 10000));
      }
    }
    showPaused('{{.AppName}} did not start in time. Try again or check your session.');
  }
  </script>
</body>
</html>
`

// sporedInstallerPrelude emits the compiled-in signing key and the one shared
// download-verify-install shell function, for splicing into user-data ahead of
// any call to it.
//
// Both app user-data paths used to install spored with a bare curl, a chmod and
// `mv ... || true` — no checksum, no signature, and the install failing
// swallowed — while the boot path a few files away had done it properly since
// spore-host#440. They now call the same function, so there is one
// implementation to get right instead of three to keep in step
// (GHSA-3x4q-99gh-fxhx, #819).
// sporedInstallerSentinel is the line each user-data template carries where the
// installer belongs. A sentinel rather than a Sprintf verb because these
// templates already take 8-10 positional arguments, and an explicit %[n]s resets
// the index for every implicit verb after it — go vet caught that immediately,
// but the quiet version of the same mistake is shifting one argument and
// producing a script that still builds.
const sporedInstallerSentinel = "# __SPORED_INSTALLER__"

// spliceSporedInstaller replaces the sentinel with the signing key, the spored
// version to install (this spawn's release, #1412) and the one shared
// download-verify-install shell function.
//
// Both app user-data paths used to install spored with a bare curl, a chmod and
// an "mv ... || true" — no checksum, no signature, and the install failing
// swallowed — while the boot path a few files away had done it properly since
// spore-host#440. They now call the same function, so there is one
// implementation to get right instead of three to keep in step
// (GHSA-3x4q-99gh-fxhx, #819).
//
// If the sentinel is absent the script is returned unchanged, which would be a
// silent downgrade — so TestEveryAppUserDataInstallsSporedVerified asserts the
// generated output, not this function.
//
// readsLaunchConfig is whether the launch has a launch config object (#1359):
// a web app does (app-mode, ready-port, web-auth), a DCV app does not (its
// dcv-session-id and app-name are tags). A dev build of spawn then installs
// only a spored that reads it (#1419).
func spliceSporedInstaller(script string, readsLaunchConfig bool) string {
	return strings.Replace(script, sporedInstallerSentinel,
		shellmin.Strip(sporedinstall.KeySetupScript())+sporedinstall.PinScriptFor(launcher.SporedVersion(), readsLaunchConfig)+
			shellmin.Strip(sporedinstall.VerifiedInstallFunc()), 1)
}
