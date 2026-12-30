/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package scraper

import (
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// This file reads a model identity from the ways runtimes are started in
// practice that a "--flag value" pair in the container's args does not
// cover: a command instead of args, a shell wrapper ("sh -c 'vllm serve
// <model>'"), a positional model after a subcommand, a runtime's own
// short flags, and a post-start hook. Each form here is taken from the
// runtime's own documentation or deployment chart; docs/scraper-heuristics.md
// lists them with their sources.
//
// The rules stay conservative. A value that contains a shell or
// Kubernetes variable the spec does not state names no model. A runtime's
// own syntax (llama.cpp's "-m", a positional after "vllm serve") is read
// only in a container whose image matched that runtime.

// invocation is one command line a container runs, as words, with the
// path of each word's source for the evidence locator.
type invocation struct {
	words []string
	// unresolved[i] is true when words[i] refers to a variable whose
	// value the spec does not state.
	unresolved []bool
	// locator returns the evidence locator for the claim found at the
	// words i..j, described by what (a flag, or a subcommand).
	locator func(i, j int, what string) string
	// args is true for the container's own args list, where argModels
	// already applied the configured flag allowlist.
	args bool
	// entrypoint is true when words are the args of a container that
	// sets no command: they are passed to the image's entrypoint.
	entrypoint bool
}

// runtimeFlags are flags that name a model for one runtime only. They
// are too short or too generic to read in any container ("-m" is also
// Python's module flag).
var runtimeFlags = map[string][]string{
	"llama.cpp": {"-m", "-hf", "-hfr", "--hf-repo", "-mu", "--model-url"},
	"triton":    {"--load-model"},
}

// runtimeFileFlags name the file of a repository model (llama.cpp's
// --hf-file); the value is recorded on the model the same command names.
var runtimeFileFlags = map[string][]string{
	"llama.cpp": {"-hff", "--hf-file"},
}

// runtimeSubcommands are "<binary> <subcommand> <model>" forms.
var runtimeSubcommands = map[string][]struct{ binary, sub string }{
	"vllm":    {{"vllm", "serve"}},
	"ollama":  {{"ollama", "pull"}, {"ollama", "run"}},
	"localai": {{"local-ai", "run"}},
}

// runtimeEnvNames are variables that name the model for one runtime
// only. MODEL_ID is how the Hugging Face servers take their --model-id
// from the environment (it is in their launcher reference, and Helm
// charts set it more often than the flag); in other containers the same
// name is an ordinary variable, often one the args refer to.
var runtimeEnvNames = map[string][]string{
	"tgi": {"MODEL_ID"},
	"tei": {"MODEL_ID"},
}

// entrypointPositional lists the runtimes whose image entrypoint takes
// the model as its first argument (vLLM's image runs "vllm serve").
var entrypointPositional = map[string]bool{"vllm": true}

// revisionFlag pins the revision of a hub model (TGI, TEI, vLLM, Infinity).
const revisionFlag = "--revision"

// invocationModels returns the model claims of container c that
// argModels and envVarModels do not make. runtime is the runtime its
// image matched, or "". containerLocator is the path of the container.
func invocationModels(c corev1.Container, runtime, containerLocator string, cfg *InferenceConfig, claimed []Component) []Component {
	var out []Component
	seen := map[string]bool{}
	// The runtime's own variables, unless the container already names
	// that model another way (args that refer to the variable do).
	if names := runtimeEnvNames[runtime]; len(names) > 0 {
		resolved, _ := resolveSpecEnv(c.Env)
		for i, e := range c.Env {
			if !contains(names, e.Name) || !resolved[i].ok || resolved[i].value == "" || cfg.IsModelEnvVarName(e.Name) {
				continue
			}
			already := false
			for _, m := range claimed {
				already = already || m.Name == resolved[i].value
			}
			if already {
				continue
			}
			props := map[string]string{
				"identity.confidence": "claimed",
				"identity.envVarName": strings.Join(append([]string{e.Name}, resolved[i].refs...), ","),
			}
			if c.Name != "" {
				props["container.name"] = c.Name
			}
			out = append(out, Component{
				Type:       ComponentMLModel,
				Name:       TruncateString(resolved[i].value, MaxComponentNameLength),
				Confidence: ConfidenceInferred,
				Evidence:   Evidence{Source: SourceEnvVar, Locator: fmt.Sprintf("%s.env[%d](%s)", containerLocator, i, e.Name)},
				Properties: props,
			})
		}
	}
	add := func(name, locator string, props map[string]string) {
		name = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(name, "\n", " "), "\r", " "))
		if name == "" || seen[name+"\x00"+locator] {
			return
		}
		seen[name+"\x00"+locator] = true
		props["identity.confidence"] = "claimed"
		if c.Name != "" {
			props["container.name"] = c.Name
		}
		out = append(out, Component{
			Type:       ComponentMLModel,
			Name:       TruncateString(name, MaxComponentNameLength),
			Confidence: ConfidenceDeclared,
			Evidence:   Evidence{Source: SourceContainerArg, Locator: locator},
			Properties: props,
		})
	}
	for _, inv := range containerInvocations(c, containerLocator) {
		first := len(out)
		w := inv.words
		value := func(i int) (string, bool) {
			if i >= len(w) || inv.unresolved[i] || w[i] == "" || strings.HasPrefix(w[i], "-") {
				return "", false
			}
			return w[i], true
		}
		for i := 0; i < len(w); i++ {
			flag, joined, isJoined := strings.Cut(w[i], "=")
			isRuntimeFlag := contains(runtimeFlags[runtime], flag)
			// The configured allowlist was applied to the args list by
			// argModels; here it is applied to the other command lines.
			isGlobalFlag := !inv.args && cfg.IsModelArgFlag(flag)
			if isRuntimeFlag || isGlobalFlag {
				if isJoined {
					if joined != "" && !inv.unresolved[i] && !strings.HasPrefix(joined, "-") {
						add(joined, inv.locator(i, i, flag+"="), map[string]string{"identity.argFlag": flag})
					}
				} else if v, ok := value(i + 1); ok {
					add(v, inv.locator(i, i+1, flag), map[string]string{"identity.argFlag": flag})
					i++
				}
				continue
			}
			for _, sc := range runtimeSubcommands[runtime] {
				if path.Base(w[i]) != sc.binary || i+1 >= len(w) || w[i+1] != sc.sub {
					continue
				}
				if v, ok := value(i + 2); ok {
					add(v, inv.locator(i, i+2, sc.binary+" "+sc.sub), map[string]string{"identity.command": sc.binary + " " + sc.sub})
				}
			}
		}
		// The image's entrypoint takes the model as its first argument.
		if inv.entrypoint && entrypointPositional[runtime] && len(out) == first {
			if v, ok := value(0); ok && !isSubcommandWord(runtime, v) {
				add(v, inv.locator(0, 0, "first argument"), map[string]string{"identity.command": "entrypoint"})
			}
		}
		// A revision or a file named on the same command line belongs to
		// the model that command line names, when it names exactly one.
		if len(out)-first == 1 {
			if v := flagValue(inv, []string{revisionFlag}); v != "" {
				out[first].Properties["model.revision"] = v
			}
			if v := flagValue(inv, runtimeFileFlags[runtime]); v != "" {
				out[first].Properties["model.file"] = v
			}
		}
	}
	return out
}

// flagValue returns the stated value of the first of flags on the
// command line, or "".
func flagValue(inv invocation, flags []string) string {
	for i, word := range inv.words {
		flag, joined, isJoined := strings.Cut(word, "=")
		if !contains(flags, flag) || inv.unresolved[i] {
			continue
		}
		if isJoined {
			return joined
		}
		if i+1 < len(inv.words) && !inv.unresolved[i+1] && !strings.HasPrefix(inv.words[i+1], "-") {
			return inv.words[i+1]
		}
	}
	return ""
}

// argsRevision returns the revision the container's args pin for the
// model its args name, for the claims argModels makes.
func argsRevision(c corev1.Container) string {
	expanded := expandArgs(c.Args, c.Env)
	inv := invocation{words: expanded.args, unresolved: make([]bool, len(expanded.args))}
	for i := range inv.unresolved {
		inv.unresolved[i] = expanded.unresolved[i]
	}
	return flagValue(inv, []string{revisionFlag})
}

// argModelIndexes returns the indexes of the models claimed from a
// container's args.
func argModelIndexes(models []Component) []int {
	var out []int
	for i, m := range models {
		if m.Evidence.Source == SourceContainerArg {
			out = append(out, i)
		}
	}
	return out
}

func isSubcommandWord(runtime, word string) bool {
	for _, sc := range runtimeSubcommands[runtime] {
		if word == sc.sub || path.Base(word) == sc.binary {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// containerInvocations returns the command lines container c runs: its
// args, its command, the script of a shell wrapper, and its post-start
// hook.
func containerInvocations(c corev1.Container, containerLocator string) []invocation {
	var out []invocation
	command := expandArgs(c.Command, c.Env)
	args := expandArgs(c.Args, c.Env)
	list := func(e expandedArgs, field string, isArgs bool) invocation {
		un := make([]bool, len(e.args))
		for i := range un {
			un[i] = e.unresolved[i]
		}
		return invocation{
			words: e.args, unresolved: un, args: isArgs,
			entrypoint: isArgs && len(c.Command) == 0,
			locator: func(i, j int, what string) string {
				if i == j {
					return fmt.Sprintf("%s.%s[%d](%s)", containerLocator, field, i, what)
				}
				return fmt.Sprintf("%s.%s[%d %d](%s)", containerLocator, field, i, j, what)
			},
		}
	}
	if script, field, idx, ok := shellScript(command.args, args.args); ok {
		// The container runs a shell: what it starts is in the script.
		out = append(out, scriptInvocations(script, fmt.Sprintf("%s.%s[%d]", containerLocator, field, idx))...)
	} else if !isShell(command.args) {
		// (A shell given a script file runs whatever the file says; its
		// arguments are not a command line this can read.)
		if len(args.args) > 0 {
			out = append(out, list(args, "args", true))
		}
		if len(command.args) > 0 {
			out = append(out, list(command, "command", false))
		}
	}
	if c.Lifecycle != nil && c.Lifecycle.PostStart != nil && c.Lifecycle.PostStart.Exec != nil {
		hook := c.Lifecycle.PostStart.Exec.Command
		base := containerLocator + ".lifecycle.postStart.exec.command"
		if script, _, idx, ok := shellScript(hook, nil); ok {
			out = append(out, scriptInvocations(script, fmt.Sprintf("%s[%d]", base, idx))...)
		} else if len(hook) > 0 {
			out = append(out, invocation{
				words: hook, unresolved: make([]bool, len(hook)),
				locator: func(i, j int, what string) string {
					return fmt.Sprintf("%s[%d %d](%s)", base, i, j, what)
				},
			})
		}
	}
	return out
}

// isShell reports whether command starts a shell.
func isShell(command []string) bool {
	if len(command) == 0 {
		return false
	}
	switch path.Base(command[0]) {
	case "sh", "bash", "dash", "ash", "zsh":
		return true
	}
	return false
}

// shellScript reports whether command followed by args is a shell
// started with a script ("sh -c <script>"), and returns the script with
// the field and index it was read from.
func shellScript(command, args []string) (script, field string, idx int, ok bool) {
	if !isShell(command) {
		return "", "", 0, false
	}
	all := append(append([]string(nil), command...), args...)
	for i := 1; i < len(all); i++ {
		w := all[i]
		if !strings.HasPrefix(w, "-") {
			return "", "", 0, false // a script file, not an inline script
		}
		if strings.HasPrefix(w, "--") || !strings.Contains(w, "c") {
			continue
		}
		if i+1 >= len(all) {
			return "", "", 0, false
		}
		if i+1 < len(command) {
			return all[i+1], "command", i + 1, true
		}
		return all[i+1], "args", i + 1 - len(command), true
	}
	return "", "", 0, false
}

// scriptInvocations splits a shell script into its simple commands. It
// is a reader for the scripts deployment manifests carry ("vllm serve
// <model> --port 8000", a wait loop followed by "ollama pull <model>"),
// not a shell: a word with a variable, a command substitution or a glob
// is marked unresolved and names nothing.
func scriptInvocations(script, locator string) []invocation {
	var out []invocation
	var words []string
	var unresolved []bool
	var word strings.Builder
	inWord, bad := false, false
	endWord := func() {
		if inWord {
			words = append(words, word.String())
			unresolved = append(unresolved, bad)
		}
		word.Reset()
		inWord, bad = false, false
	}
	endCommand := func() {
		endWord()
		if len(words) > 0 {
			w, u := words, unresolved
			out = append(out, invocation{
				words: w, unresolved: u,
				locator: func(_, _ int, what string) string {
					return fmt.Sprintf("%s(script: %s)", locator, what)
				},
			})
		}
		words, unresolved = nil, nil
	}
	r := []rune(script)
	for i := 0; i < len(r); i++ {
		ch := r[i]
		switch {
		case ch == '\\' && i+1 < len(r):
			i++
			if r[i] != '\n' { // a backslash-newline joins two lines
				word.WriteRune(r[i])
				inWord = true
			}
		case ch == '\'' || ch == '"':
			inWord = true
			for i++; i < len(r) && r[i] != ch; i++ {
				if ch == '"' && (r[i] == '$' || r[i] == '`') {
					bad = true
				}
				word.WriteRune(r[i])
			}
		case ch == '#' && !inWord:
			for i < len(r) && r[i] != '\n' {
				i++
			}
			endCommand()
		case ch == '\n' || ch == ';' || ch == '|' || ch == '&' || ch == '(' || ch == ')' || ch == '{' || ch == '}':
			endCommand()
		case ch == ' ' || ch == '\t':
			endWord()
		default:
			if ch == '$' || ch == '`' || ch == '*' || ch == '?' {
				bad = true
			}
			word.WriteRune(ch)
			inWord = true
		}
	}
	endCommand()
	return out
}

// runtimeModelPaths are mount paths at which one runtime keeps its
// models, beside the configured model volume paths: Ollama's store, and
// the cache directory the Hugging Face servers document ("-v
// $volume:/data").
var runtimeModelPaths = map[string][]string{
	"ollama":   {"/root/.ollama"},
	"tgi":      {"/data"},
	"tei":      {"/data"},
	"infinity": {"/data"},
}

// runtimeModelPathEnv names the variable with which one runtime is told
// where its models are (Ollama's OLLAMA_MODELS).
var runtimeModelPathEnv = map[string]string{"ollama": "OLLAMA_MODELS"}

// isRuntimeModelPath reports whether mountPath holds runtime's models:
// it is, or is under, a path at which the runtime keeps them, or it is,
// or contains, the directory the container's env points the runtime at.
func isRuntimeModelPath(runtime, mountPath string, env []corev1.EnvVar) bool {
	within := func(dir, p string) bool { return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }
	for _, p := range runtimeModelPaths[runtime] {
		if within(p, mountPath) {
			return true
		}
	}
	if name := runtimeModelPathEnv[runtime]; name != "" {
		resolved, _ := resolveSpecEnv(env)
		for i, e := range env {
			if e.Name == name && resolved[i].ok && strings.HasPrefix(resolved[i].value, "/") && within(mountPath, path.Clean(resolved[i].value)) && mountPath != "/" {
				return true
			}
		}
	}
	return false
}
