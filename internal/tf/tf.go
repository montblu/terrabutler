package tf

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/montblu/terrabutler/internal/logger"
	"github.com/montblu/terrabutler/internal/settings"
	"github.com/montblu/terrabutler/internal/utils"
	"github.com/spf13/afero"

	"golang.org/x/term"
)

// User-Agent
const apnUserAgent = "APN_1.1/pc_2me4418zjym9qcbpo4pbtq8rl$"

// userAgent is appended to Terraform's HTTP User-Agent via TF_APPEND_USER_AGENT.
// It is normally set once at startup by SetUserAgent, but is stored behind an
// atomic.Pointer so concurrent reads/writes stay race-free even if that
// startup-ordering assumption changes later (e.g. a per-command override).
var userAgent atomic.Pointer[string]

func init() {
	def := apnUserAgent + " terrabutler"
	userAgent.Store(&def)
}

// SetUserAgent configures the User-Agent suffix Terraform reports, based on the
// build version. Call once at startup before any terraform command runs.
func SetUserAgent(version string) {
	v := apnUserAgent + " terrabutler/" + version
	userAgent.Store(&v)
}

// TerraformEnv returns the parent environment augmented with TF_APPEND_USER_AGENT
// so every terraform invocation identifies itself as terrabutler.
func TerraformEnv() []string {
	return append(os.Environ(), "TF_APPEND_USER_AGENT="+*userAgent.Load())
}

// Used for generate-options, prints arguments
func ArgsPrint(command string, site string, fs afero.Fs) string {
	var needed_options string
	switch command {
	case "init":
		needed_options = "backend"
	case "plan", "apply":
		needed_options = "var"
	default:
		needed_options = ""
	}

	options := NeededOptionsBuilder(needed_options, site, fs)
	return strings.Join(options, " ")
}

// Create array of needed options for backend or var files
func NeededOptionsBuilder(needed_options string, site string, fs afero.Fs) []string {
	org := settings.Conf.String("general.organization")
	default_env := settings.Conf.String("environments.default.name")
	current_env := utils.GetCurrentEnv(fs)

	switch needed_options {
	case "backend":
		backend_dir := utils.Paths["backends"]

		if site == "inception" { // Init inception with default ENV
			return []string{"-backend-config", backend_dir + "/" + org + "-" + default_env + "-inception.tfvars"}
		} else {
			return []string{"-backend-config", backend_dir + "/" + org + "-" + current_env + "-" + site + ".tfvars"}
		}
	case "var":
		variables_dir := utils.Paths["variables"]

		return []string{"-var-file", variables_dir + "/global.tfvars",
			"-var-file", variables_dir + "/" + org + "-" + current_env + ".tfvars",
			"-var-file", variables_dir + "/" + org + "-" + current_env + "-" + site + ".tfvars"}

	default:
		return []string{}
	}
}

// Command builder
func CommandBuilder(command string, site string, args []string, options []string, needed_options string, fs afero.Fs) []string {

	base_command := []string{"terraform"}
	base_command = append(base_command, strings.Split(command, " ")...)

	if needed_options == "backend" || needed_options == "var" {
		aux := NeededOptionsBuilder(needed_options, site, fs)
		base_command = append(base_command, aux...)
	}

	base_command = append(base_command, options...)
	base_command = append(base_command, args...)

	return base_command
}

// trapTerminationSignals stops Go from killing terrabutler immediately on
// SIGINT/SIGTERM, so we can wait for terraform to exit cleanly instead.
// We don't forward the signal to terraform ourselves - it's already in our
// process group, so the terminal sends it there directly. Forwarding it again
// was the bug in #234: terraform got the signal twice and treated that as a
// hard-stop instead of a graceful shutdown.
func trapTerminationSignals(cmd *exec.Cmd) (stop func()) {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for range sigChan {
			// Just drain - terraform already got the signal.
		}
	}()
	return func() {
		signal.Stop(sigChan)
		close(sigChan)
	}
}

// Main runner function, which forms a terraform command and executes it
func CommandRunner(command string, site string, args []string, options []string, needed_options string, fs afero.Fs) error {

	// Verifies if terraform exists
	_, err := exec.LookPath("terraform")
	if err != nil {
		return errors.New("no Terraform executable found. Please install Terraform")
	}

	// Builds the terraform command
	runner_command := CommandBuilder(command, site, args, options, needed_options, fs)

	// Executes the command
	return Runner(runner_command, site, fs)

}

// Executes a command with its output on the console
func Runner(command []string, site string, fs afero.Fs) error {

	// Runs the terraform command
	//nolint:gosec // the command is built from internal constants, not user input
	cmd := exec.Command(command[0], command[1:]...)
	// Changes the current directory
	cmd.Dir = utils.Paths["root"] + "/site_" + site
	// Advertises terrabutler in Terraform's User-Agent
	cmd.Env = TerraformEnv()
	// Uses the console input
	cmd.Stdin = os.Stdin
	// Prints the output to the console
	cmd.Stdout = os.Stdout
	// Prints the errors to the console
	cmd.Stderr = os.Stderr

	// Starts the command first so cmd.Process is fully assigned before the
	// signal-trap goroutine reads it, avoiding a data race with exec.Cmd.Start().
	if err := cmd.Start(); err != nil {
		return errors.New("There was an error during execution of terraform " + command[0] + " in the site " + site + " in the environment " + utils.GetCurrentEnv(fs) + ", Error: " + err.Error())
	}

	// Trap ctrl+C and just wait for terraform
	stop := trapTerminationSignals(cmd)
	defer stop()

	// Waits for the command to finish
	err := cmd.Wait()
	if err != nil {
		return errors.New("There was an error during execution of terraform " + command[0] + " in the site " + site + " in the environment " + utils.GetCurrentEnv(fs) + ", Error: " + err.Error())
	}
	return nil
}

// Runner function form a terraform commands that require no output visible
func CommandRunnerNoVisibleOutput(command string, site string, args []string, options []string, needed_options string, fs afero.Fs) ([]byte, error) {

	// Verifies if terraform exists
	_, err := exec.LookPath("terraform")
	if err != nil {
		return nil, errors.New("no Terraform executable found. Please install Terraform")
	}

	// Builds the terraform command
	runner_command := CommandBuilder(command, site, args, options, needed_options, fs)

	// Executes the command
	return RunnerNoVisibleOutput(runner_command, site, TerraformEnv(), fs)

}

// Execute a command with a defined environment variables and no visible output
func RunnerNoVisibleOutput(command []string, site string, envVars []string, fs afero.Fs) ([]byte, error) {

	//nolint:gosec // the command is built from internal constants, not user input
	cmd := exec.Command(command[0], command[1:]...)
	// Changes the current directory
	cmd.Dir = utils.Paths["root"] + "/site_" + site
	// Defining Environment Variables
	cmd.Env = envVars
	// Enabling error output
	cmd.Stderr = os.Stderr
	// Captures stdout manually since cmd.Output() would call Start() internally,
	// which must happen before trapTerminationSignals is set up (see below).
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	// Starts the command first so cmd.Process is fully assigned before the
	// signal-trap goroutine reads it, avoiding a data race with exec.Cmd.Start().
	if err := cmd.Start(); err != nil {
		return nil, errors.New("There was an error during execution of " + strings.Join(command, " ") + " in the site " + site + " in the environment " + utils.GetCurrentEnv(fs) + ", Error: " + err.Error())
	}

	// Trap ctrl+C and just wait for terraform
	stop := trapTerminationSignals(cmd)
	defer stop()

	// Waits for the command to finish
	err := cmd.Wait()
	if err != nil {
		return nil, errors.New("There was an error during execution of " + strings.Join(command, " ") + " in the site " + site + " in the environment " + utils.GetCurrentEnv(fs) + ", Error: " + err.Error())
	}
	return stdout.Bytes(), nil
}

// New commands to be used in all sites
func DestroyAllSites(fs afero.Fs) error {
	sites := settings.Conf.Strings("sites.ordered")
	slices.Reverse(sites)
	for _, site := range sites {
		err := CommandRunner("destroy", site, []string{}, []string{"-auto-approve"}, "var", fs)
		if err != nil {
			return errors.New("Error destroying all sites, during site " + site + ", Error: " + err.Error())
		}

	}
	return nil
}

func ApplyAllSites(fs afero.Fs) error {
	sites := settings.Conf.Strings("sites.ordered")
	for _, site := range sites {
		if site != "inception" {
			err := CommandRunner("init", site, []string{}, []string{"-reconfigure"}, "backend", fs)
			if err != nil {
				return errors.New("Error initializing site during apply-all, site " + site + ", Error: " + err.Error())
			}
		}
		err := CommandRunner("apply", site, []string{}, []string{"-auto-approve"}, "var", fs)
		if err != nil {
			return errors.New("Error applying all sites, during site " + site + ", Error: " + err.Error())
		}
	}
	return nil
}

// Creating var for mockable function in tests
var commandRunnerNoVisibleOutputVar = CommandRunnerNoVisibleOutput

func InitAllSites(env string, fs afero.Fs) error {
	return initAllSites(false, fs, env)
}

// Same as InitAllSites, but also upgrades the modules and providers of every site, inception included
func UpgradeAllSites(env string, fs afero.Fs) error {
	return initAllSites(true, fs, env)
}

// Options used to init a site when initializing all sites
func initAllSitesOptions(site string, upgrade bool) []string {
	options := []string{}
	// Inception keeps its saved backend configuration, since it holds the current environment.
	if site != "inception" {
		options = append(options, "-reconfigure")
	}
	if upgrade {
		options = append(options, "-upgrade")
	}
	return options
}

func initAllSites(upgrade bool, fs afero.Fs, oldEnv string) error {
	sites := settings.Conf.Strings("sites.ordered")
	newEnv := utils.GetCurrentEnv(fs)
	// Remove "inception" from the list of sites to be initialized, unless upgrading.
	if index := slices.Index(sites, "inception"); index != -1 && !upgrade {
		sites = slices.Delete(sites, index, index+1)
	}

	if len(sites) == 0 {
		return nil
	}

	total := len(sites)
	if upgrade {
		logger.Zap.Info(fmt.Sprintf("Initializing and upgrading %d sites in parallel...", total))
	} else {
		logger.Zap.Info(fmt.Sprintf("Initializing %d sites in parallel...", total))
	}

	type result struct {
		site string
		err  error
	}

	results := make(chan result, total)
	var wg sync.WaitGroup

	for _, site := range sites {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			_, err := commandRunnerNoVisibleOutputVar("init", s, []string{}, initAllSitesOptions(s, upgrade), "backend", fs)
			results <- result{site: s, err: err}
		}(site)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	isTerm := isTerminal(os.Stderr)
	completed := 0
	failed := 0
	var errs []error

	for r := range results {
		completed++

		// If there is no error in the site nor the site is inception
		// save/update the current environment of the site
		if r.err == nil && r.site != "inception" {
			// Save the current environment on the environment file of the site
			if err := utils.SaveSiteEnv(r.site, newEnv, fs); err != nil {
				errs = append(errs, fmt.Errorf("failed to save the new environment for site %s: %v", r.site, err))
			}
		}

		if r.err != nil {
			failed++
			// If the oldEnv is empty, it means InitAllSites was called from env reload
			// so isn't needed to save the old environment on the environment file of the file
			// It also isn't need to save for inception
			if oldEnv != "" && r.site != "inception"{
				// If the site failed save the environment of the site
				if err := utils.SaveSiteEnv(r.site, oldEnv, fs); err != nil {
					errs = append(errs, fmt.Errorf("failed to save the old environment for site %s: %v", r.site, err))
				}
			}
			errs = append(errs, fmt.Errorf("site %s: %w", r.site, r.err))
		}

		if isTerm {
			drawProgressBar(completed, failed, total)
		} else {
			status := "✔"
			if r.err != nil {
				status = "✗"
			}
			fmt.Fprintf(os.Stderr, "  %s site %s\n", status, r.site)
		}
	}

	if isTerm {
		fmt.Fprintln(os.Stderr)
	}

	for _, e := range errs {
		logger.Zap.Error(e.Error())
	}

	if len(errs) > 0 {
		return fmt.Errorf("%d/%d sites failed to initialize", failed, total)
	}

	logger.Zap.Info("All sites initialized successfully")
	return nil
}

func drawProgressBar(done, failed, total int) {
	const width = 30
	filled := (done * width) / total
	bar := strings.Repeat("=", filled) + strings.Repeat(" ", width-filled)

	status := fmt.Sprintf("[%s] %d/%d sites", bar, done, total)
	if failed > 0 {
		status += fmt.Sprintf(" (%d failed)", failed)
	}
	fmt.Fprintf(os.Stderr, "\r\033[K%s", status)
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}
