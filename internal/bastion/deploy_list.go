package bastion

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// declaredDeploymentsPhase is the bloc build step that deploys the
// Genesis environments the bloc config declares in bastion.deploy.
const declaredDeploymentsPhase = "declared_deployments"

// Refusal codes of the declared deployments step. Each one names the
// environment it is about, and none carries any of a deploy's output.
const (
	// CodeDeclaredDeployNameInvalid refuses a bastion.deploy entry that
	// isn't a Genesis environment name, or that the list repeats. It
	// refuses before anything reaches the bastion.
	CodeDeclaredDeployNameInvalid = "DECLARED_DEPLOY_NAME_INVALID"
	// CodeDeclaredDeployEnvFileMissing refuses an environment whose env
	// file is in none of the bastion's deployment repositories. It
	// refuses before any deploy starts.
	CodeDeclaredDeployEnvFileMissing = "DECLARED_DEPLOY_ENV_FILE_MISSING"
	// CodeDeclaredDeployEnvFileAmbiguous refuses an environment whose env
	// file is in more than one deployment repository, because the step
	// can't tell which one to deploy. It refuses before any deploy starts.
	CodeDeclaredDeployEnvFileAmbiguous = "DECLARED_DEPLOY_ENV_FILE_AMBIGUOUS"
	// CodeDeclaredDeployLookupFailed refuses when the env file lookup on
	// the bastion didn't run or gave an answer the step can't read. It
	// refuses before any deploy starts.
	CodeDeclaredDeployLookupFailed = "DECLARED_DEPLOY_LOOKUP_FAILED"
	// CodeDeclaredDeployFailed refuses when an environment's deploy didn't
	// succeed. The environments listed after it aren't attempted.
	CodeDeclaredDeployFailed = "DECLARED_DEPLOY_FAILED"
)

const (
	// maxDeclaredEnvName bounds an environment's name.
	maxDeclaredEnvName = 128
	// declaredDeployTailLines is how many of a failed deploy's last output
	// lines reach ocfp's log. Genesis already redacted them.
	declaredDeployTailLines = 40
	// declaredDeployTailLineMax bounds each of those lines, in bytes.
	declaredDeployTailLineMax = 512
	// declaredEnvLookupMark starts each line of the lookup's answer, so a
	// line that anything else printed on the session is never read as one.
	declaredEnvLookupMark = "ocfp-declared-env"
	// declaredEnvLookupFields is how many tab-separated fields each line
	// of the lookup's answer holds: the mark, the environment, how many
	// repositories hold its env file, and the repository that does.
	declaredEnvLookupFields = 4
	// declaredDeploymentsRoot is where the bastion keeps its deployment
	// repositories, as the bastion's shell environment and the bloc
	// build's own scripts name it.
	declaredDeploymentsRoot = `"${DEPLOYMENTS_DIR:-$HOME/ocfp/deployments}"`
)

// declaredEnvName is the Genesis environment-name rule. A name starts with
// a letter or digit, so it never reads as a flag or a hidden file, and it
// holds only letters, digits, dots, underscores, and dashes, so it holds
// no slash, whitespace, or shell metacharacter. A repository's directory
// name follows the same rule.
var declaredEnvName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// DeclaredDeployError is a coded refusal of the declared deployments step.
// Env names the environment it is about, and Detail is a sentence that
// holds no deploy output and no secret.
type DeclaredDeployError struct {
	Code   string
	Env    string
	Detail string
}

func (e *DeclaredDeployError) Error() string { return e.Code + ": " + e.Detail }

// FinalStep reports that the step ends at this refusal and is never
// retried, because a retry would deploy the list again from its start.
func (e *DeclaredDeployError) FinalStep() bool { return true }

func refuseDeclaredDeploy(code, env, detail string) *DeclaredDeployError {
	return &DeclaredDeployError{Code: code, Env: env, Detail: detail}
}

// deployDeclaredEnvironments is the declared_deployments step. It checks
// every name in bastion.deploy, finds every env file on the bastion, and
// only then deploys each environment in list order over the bloc build's
// session, as `genesis <env> deploy --yes --redact` with fix_on_deploy set
// to never. The first failure stops the step with a coded refusal that
// names the environment, and the later environments aren't attempted. An
// empty list deploys nothing, and the step never deploys an environment
// the list doesn't name. A deploy's output stays on the bastion, except
// for a bounded tail of a failed deploy, which Genesis already redacted.
func (m *Manager) deployDeclaredEnvironments(ctx context.Context) error {
	envs, err := checkDeclaredDeployments(m.config.Bastion.Deploy)
	if err != nil {
		return err
	}

	if len(envs) == 0 {
		m.log.Infow("The bloc config declares no Genesis environments in bastion.deploy, so the bloc build deploys none",
			"bloc", m.config.Name)

		return nil
	}

	if m.skipForDryRun("deploy the declared Genesis environments in order", "bloc", m.config.Name, "environments", envs) {
		return nil
	}

	repos, err := m.findDeclaredEnvFiles(ctx, envs)
	if err != nil {
		return err
	}

	for i, env := range envs {
		err = m.deployDeclaredEnvironment(ctx, env, repos[i], i+1, len(envs))
		if err != nil {
			return err
		}
	}

	return nil
}

// checkDeclaredDeployments checks every entry of the list against the
// Genesis environment-name rule before anything runs, and refuses a name
// the list repeats. It returns the list unchanged.
func checkDeclaredDeployments(envs []string) ([]string, error) {
	seen := make(map[string]struct{}, len(envs))

	for _, env := range envs {
		reason := declaredEnvNameProblem(env)
		if reason != "" {
			return nil, refuseDeclaredDeploy(CodeDeclaredDeployNameInvalid, env,
				fmt.Sprintf("the bastion.deploy entry %s is not a Genesis environment name, because %s, so nothing was deployed",
					strconv.Quote(env), reason))
		}

		if _, dup := seen[env]; dup {
			return nil, refuseDeclaredDeploy(CodeDeclaredDeployNameInvalid, env,
				fmt.Sprintf("bastion.deploy names %s more than once, so nothing was deployed", strconv.Quote(env)))
		}

		seen[env] = struct{}{}
	}

	return envs, nil
}

// declaredEnvNameProblem returns why name isn't a Genesis environment
// name, or the empty string when it is one.
func declaredEnvNameProblem(name string) string {
	switch {
	case name == "":
		return "it is empty"
	case len(name) > maxDeclaredEnvName:
		return fmt.Sprintf("it is longer than %d characters", maxDeclaredEnvName)
	case strings.HasPrefix(name, "-"):
		return "it starts with a dash"
	case strings.Contains(name, ".."):
		return "it holds two dots in a row"
	case !declaredEnvName.MatchString(name):
		return "it must start with a letter or a digit and hold only letters, digits, dots, underscores, and dashes"
	default:
		return ""
	}
}

// findDeclaredEnvFiles finds, on the bastion, the one deployment repository
// that holds each environment's env file, and returns the repositories'
// directory names in list order. It runs one lookup for the whole list
// before any deploy starts, and it refuses an environment whose env file
// no repository holds, or more than one does.
func (m *Manager) findDeclaredEnvFiles(ctx context.Context, envs []string) ([]string, error) {
	result, err := m.sshClient.ExecuteCommand(ctx, declaredEnvLookupCommand(envs))
	if err != nil || result == nil || result.ExitCode != 0 {
		m.log.Errorw("The lookup of the declared deployments' env files did not run on the bastion",
			"bloc", m.config.Name, "error", err)

		return nil, refuseDeclaredDeploy(CodeDeclaredDeployLookupFailed, "",
			"the lookup of the declared deployments' env files did not run on the bastion, so nothing was deployed")
	}

	return parseDeclaredEnvLookup(envs, result.Stdout)
}

// declaredEnvLookupCommand returns the command that looks for each
// environment's env file. A repository is a directory under the deployment
// root that holds a .genesis directory, and an environment's env file is
// the regular file <env>.yml at the repository's top. For each environment
// in order, it prints one line with the mark, the name, how many
// repositories hold the env file, and the last one that does. It runs no
// genesis command and changes nothing.
func declaredEnvLookupCommand(envs []string) string {
	words := make([]string, len(envs))
	for i, env := range envs {
		words[i] = deployShellWord(env)
	}

	return "root=" + declaredDeploymentsRoot + "; " +
		"for env in " + strings.Join(words, " ") + "; do " +
		`n=0; repo=""; ` +
		`for dir in "$root"/*/; do ` +
		`if [ -d "${dir}.genesis" ] && [ -f "${dir}${env}.yml" ] && [ ! -L "${dir}${env}.yml" ]; then ` +
		`n=$((n+1)); repo="$(basename "$dir")"; ` +
		"fi; done; " +
		`printf '` + declaredEnvLookupMark + `\t%s\t%s\t%s\n' "$env" "$n" "$repo"; ` +
		"done"
}

// parseDeclaredEnvLookup reads the lookup's answer. It reads only the
// lines that start with the mark, and it wants exactly one for each
// environment, in list order.
func parseDeclaredEnvLookup(envs []string, stdout string) ([]string, error) {
	unreadable := refuseDeclaredDeploy(CodeDeclaredDeployLookupFailed, "",
		"the lookup of the declared deployments' env files gave an answer that could not be read, so nothing was deployed")

	var rows [][]string

	for line := range strings.SplitSeq(stdout, "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if fields[0] != declaredEnvLookupMark {
			continue
		}

		if len(fields) != declaredEnvLookupFields {
			return nil, unreadable
		}

		rows = append(rows, fields[1:])
	}

	if len(rows) != len(envs) {
		return nil, unreadable
	}

	repos := make([]string, len(envs))

	for i, env := range envs {
		row := rows[i]
		if row[0] != env {
			return nil, unreadable
		}

		count, err := strconv.Atoi(row[1])
		if err != nil {
			return nil, unreadable
		}

		switch {
		case count == 0:
			return nil, refuseDeclaredDeploy(CodeDeclaredDeployEnvFileMissing, env,
				fmt.Sprintf("the env file %s.yml of the declared deployment %s is in none of the bastion's deployment repositories, "+
					"so nothing was deployed", env, strconv.Quote(env)))
		case count > 1:
			return nil, refuseDeclaredDeploy(CodeDeclaredDeployEnvFileAmbiguous, env,
				fmt.Sprintf("the env file %s.yml of the declared deployment %s is in %d of the bastion's deployment repositories, "+
					"so the bloc build can't tell which to deploy and deployed nothing", env, strconv.Quote(env), count))
		case count < 0 || declaredEnvNameProblem(row[2]) != "":
			return nil, unreadable
		}

		repos[i] = row[2]
	}

	return repos, nil
}

// declaredDeployCommand returns the command that deploys env from the
// repository repo. It puts linuxbrew on PATH inline, because the session
// isn't a login shell, sets fix_on_deploy to never for genesis alone,
// because no one is there to answer its question, and joins the deploy's
// two output streams so a failure's tail keeps their order.
func declaredDeployCommand(env, repo string) string {
	return brewShellEnvSetup +
		"{ cd -- " + declaredDeploymentsRoot + "/" + deployShellWord(repo) +
		" && GENESIS_FIX_ON_DEPLOY=never genesis " + deployShellWord(env) + " deploy --yes --redact; } 2>&1"
}

// deployDeclaredEnvironment deploys one environment and refuses, naming
// it, when the deploy didn't succeed.
func (m *Manager) deployDeclaredEnvironment(ctx context.Context, env, repo string, position, total int) error {
	m.log.Infow("Deploying a declared Genesis environment",
		"bloc", m.config.Name, "environment", env, "position", position, "of", total)

	start := time.Now()

	result, err := m.sshClient.ExecuteCommand(ctx, declaredDeployCommand(env, repo))
	if err == nil && result != nil && result.ExitCode == 0 {
		m.log.Infow("Deployed a declared Genesis environment",
			"bloc", m.config.Name, "environment", env, "duration", time.Since(start).Round(time.Second).String())

		return nil
	}

	if result == nil {
		m.log.Errorw("A declared Genesis environment's deploy did not finish over the bloc build's session",
			"bloc", m.config.Name, "environment", env, "error", err)

		return refuseDeclaredDeploy(CodeDeclaredDeployFailed, env,
			fmt.Sprintf("the deploy of the declared deployment %s did not finish over the bloc build's session, "+
				"so the bloc build stopped and attempted none of the environments listed after it", strconv.Quote(env)))
	}

	m.log.Errorw("A declared Genesis environment's deploy failed, and the last lines of its redacted output follow",
		"bloc", m.config.Name, "environment", env, "exit_code", result.ExitCode,
		"output_tail", declaredDeployTail(result.Stdout+result.Stderr))

	return refuseDeclaredDeploy(CodeDeclaredDeployFailed, env,
		fmt.Sprintf("the deploy of the declared deployment %s ended with status %d, "+
			"so the bloc build stopped and attempted none of the environments listed after it", strconv.Quote(env), result.ExitCode))
}

// declaredDeployTail returns at most the last declaredDeployTailLines
// lines of a failed deploy's output, each cut to declaredDeployTailLineMax
// bytes, with any secret the log's own redaction knows taken out as well.
func declaredDeployTail(output string) string {
	output = strings.TrimRight(output, "\r\n")
	if output == "" {
		return ""
	}

	lines := strings.Split(output, "\n")
	if len(lines) > declaredDeployTailLines {
		lines = lines[len(lines)-declaredDeployTailLines:]
	}

	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if len(line) > declaredDeployTailLineMax {
			cut := declaredDeployTailLineMax
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}

			line = line[:cut] + "…"
		}

		lines[i] = line
	}

	return logger.RedactSecrets(strings.Join(lines, "\n"))
}

// deployShellWord quotes s as one shell word.
func deployShellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
