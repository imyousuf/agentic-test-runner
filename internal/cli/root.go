// Package cli implements the command-line interface for ATR.
package cli

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	cfgFile string
	verbose bool
)

// rootCmd is the base command.
var rootCmd = &cobra.Command{
	Use:   "atr",
	Short: "Agentic Test Runner - AI-powered command failure analysis",
	Long: `ATR (Agentic Test Runner) executes shell commands and uses AI to analyze failures.

When a command fails, ATR engages an AI agent that can:
  - Analyze the failure output
  - Run additional diagnostic commands
  - Read source files and configuration
  - Search the codebase for related code

The agent iteratively investigates until it understands the failure,
then provides a clear explanation and actionable recommendations.

Exit codes: 0 passed, 1 the thing under test is broken, 2 the run could not
decide (missing input, browser or model unavailable). See 'atr run --help'.

Examples:
  # Run tests and analyze failures
  atr run --cmd "go test ./..." --cwd "/path/to/project"

  # With additional context
  atr run --cmd "npm test" --context "Running integration tests for auth module"

  # Using the pro model for complex issues
  atr run --cmd "make build" --model pro`,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		// Skip auto-update check for update and version commands
		if cmd.Name() == "update" || cmd.Name() == "version" {
			return
		}
		// Nor in a recorder "atr record start" spawned. Its parent checked
		// already, and the check can take longer than the parent waits for it
		// to start recording -- or replace the binary while it does.
		if detached() {
			return
		}
		CheckAndAutoUpdate()
	},
}

// Execute runs the root command.
func Execute() error {
	return rootCmd.Execute()
}

func init() {
	cobra.OnInitialize(initConfig)

	// Persistent flags (available to all subcommands)
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default: ~/.atr/config.yaml)")
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "verbose output")

	// LLM backend flags
	rootCmd.PersistentFlags().String("backend", "", "LLM backend: claude-cli, gemini-cli, gemini-api, or vertex-ai")
	rootCmd.PersistentFlags().String("api-key", "", "Gemini API key")
	rootCmd.PersistentFlags().String("project", "", "GCP project for Vertex AI")
	rootCmd.PersistentFlags().String("location", "", "GCP location for Vertex AI")
	rootCmd.PersistentFlags().String("model", "", "Model: flash/pro (API backends) or opus/sonnet/haiku (claude-cli)")

	// Bind flags to viper - use panic since the application can't function properly without flag binding
	bindFlag := func(key, flag string) {
		if err := viper.BindPFlag(key, rootCmd.PersistentFlags().Lookup(flag)); err != nil {
			panic(fmt.Sprintf("failed to bind %s flag: %v", flag, err))
		}
	}
	bindFlag("config_file", "config") // Bind config flag for config.Load() to access
	bindFlag("backend", "backend")
	bindFlag("gemini.api_key", "api-key")
	bindFlag("vertex.project", "project")
	bindFlag("vertex.location", "location")
	bindFlag("model", "model")

	// Add subcommands
	rootCmd.AddCommand(newRunCmd())
	rootCmd.AddCommand(newVersionCmd())
	rootCmd.AddCommand(newConfigCmd())
	rootCmd.AddCommand(newBrowserCmd())
	rootCmd.AddCommand(newComputerCmd())
	rootCmd.AddCommand(newTestCmd())
	rootCmd.AddCommand(newHistoryCmd())
	rootCmd.AddCommand(newRefactorOpsCmd())
	rootCmd.AddCommand(newUpdateCmd())
	rootCmd.AddCommand(newTestCmdEnvCmd())
	rootCmd.AddCommand(newMCPCmd())
	rootCmd.AddCommand(newExtensionCmd())
	rootCmd.AddCommand(newWatchCmd())
	rootCmd.AddCommand(newEventsCmd())
	rootCmd.AddCommand(newRemoteCmd())
	rootCmd.AddCommand(newRecordCmd())
	rootCmd.AddCommand(newInstallCompletionCmd())
}

// initConfig reads in config file and ENV variables if set.
func initConfig() {
	if cfgFile != "" {
		viper.SetConfigFile(cfgFile)
	}
}
