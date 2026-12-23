package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/owainlewis/machinist/internal/harness"
	"github.com/owainlewis/machinist/internal/protocol"
	"github.com/owainlewis/machinist/internal/runner"
	"github.com/spf13/cobra"
)

// newAgentCommand runs one of the factory's agents inside a step. A preset
// step with agent: <name> runs it.
func newAgentCommand(options *commandOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "agent <name>",
		Short: "Run one of the factory's agents inside a step",
		Long: "Run the agent in $MACHINIST_DIR/agents/<name>.md on the job's prompt. Its system prompt is where it is working, " +
			"then prompts/rules.md if there is one, then the agent file's prompt. MACHINIST_HARNESS and MACHINIST_MODEL, when set, " +
			"override the harness and model from the agent file. Progress prints as readable lines, " +
			"and the tokens and cost the agent reports are recorded. It exits with the agent's exit code.",
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			control := os.Getenv("MACHINIST_DIR")
			if control == "" {
				return errors.New("machinist agent runs inside a step, where MACHINIST_DIR is set")
			}
			system, task, agent, err := agentTurn(control, args[0])
			if err != nil {
				return err
			}
			// Copilot reads COPILOT_GITHUB_TOKEN before the run's GH_TOKEN.
			// Fail before starting it so a step never sends the repository's
			// GitHub token to the Copilot API.
			if agent.Harness == "copilot" && strings.TrimSpace(os.Getenv("COPILOT_GITHUB_TOKEN")) == "" {
				return errors.New("copilot: set COPILOT_GITHUB_TOKEN in the runner's env: to a fine-grained personal access token with the Copilot Requests permission (classic ghp_ tokens are not supported). Without it Copilot would try the run's GH_TOKEN, which is scoped to the repository and cannot make Copilot requests. Stored copilot login credentials are not used for headless runs")
			}
			argv, stdin := agent.Command(system, task)
			usagePath := filepath.Join(control, harness.UsageFile)
			harness.RecordAgent(usagePath, protocol.Agent{Name: agent.Name, Harness: agent.Harness, Model: agent.Model})
			// Claude can stop background work after ten minutes and still exit
			// successfully. Leave the deadline to the runner unless overridden.
			var env []string
			const wait = "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"
			if _, set := os.LookupEnv(wait); agent.Harness == "claude" && !set {
				env = append(env, wait+"=0")
			}
			code, err := harness.Run(command.Context(), agent.Format(), argv, strings.NewReader(stdin), options.stdout, options.stderr, usagePath, env...)
			if err != nil {
				return fmt.Errorf("agent %s: %w", agent.Name, err)
			}
			if code != 0 {
				return &runner.OutcomeError{State: runner.State(fmt.Sprintf("agent %s exited with status %d", agent.Name, code)), ExitCode: code}
			}
			return nil
		},
	}
}

// agentTurn reads the agent file and builds its system prompt and task.
func agentTurn(control, name string) (system, task string, agent harness.Agent, err error) {
	body, err := os.ReadFile(filepath.Join(control, "agents", name+".md"))
	if err != nil {
		return "", "", harness.Agent{}, fmt.Errorf("agent %s is not in the factory's agents/: %w", name, err)
	}
	agent, err = harness.ParseAgent(name, string(body))
	if err != nil {
		return "", "", harness.Agent{}, fmt.Errorf("agents/%s.md: %w", name, err)
	}
	agent, err = agent.Override(strings.TrimSpace(os.Getenv("MACHINIST_HARNESS")), strings.TrimSpace(os.Getenv("MACHINIST_MODEL")))
	if err != nil {
		return "", "", harness.Agent{}, fmt.Errorf("MACHINIST_HARNESS: %w", err)
	}
	header := fmt.Sprintf("You are working in a clone of %s on branch %s.",
		os.Getenv("MACHINIST_REPO"), os.Getenv("MACHINIST_BRANCH"))
	if baseBranch := os.Getenv("MACHINIST_BASE_BRANCH"); baseBranch != "" {
		baseRef := os.Getenv("MACHINIST_BASE_REF")
		if baseRef == "" {
			baseRef = protocol.BaseRef(baseBranch)
		}
		header += fmt.Sprintf("\nThe target base branch is %s (base ref: %s).", baseBranch, baseRef)
	}
	header += fmt.Sprintf("\nThe control directory is %s. Files named below without a path are there.", control)
	parts := []string{header}
	if rules, err := os.ReadFile(filepath.Join(control, "prompts", "rules.md")); err == nil && strings.TrimSpace(string(rules)) != "" {
		parts = append(parts, strings.TrimSpace(string(rules)))
	}
	parts = append(parts, agent.Prompt)
	prompt, err := os.ReadFile(filepath.Join(control, "prompt.md"))
	if err != nil {
		return "", "", harness.Agent{}, fmt.Errorf("read the job's prompt: %w", err)
	}
	return strings.Join(parts, "\n\n"), string(prompt), agent, nil
}
