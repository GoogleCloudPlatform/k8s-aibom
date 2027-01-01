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
	"regexp"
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
	// argsFrom is the index of the first word that comes from the
	// container's args list, where argModels already applied the
	// configured flag allowlist; len(words) when none does.
	argsFrom int
	// entrypoint is true when the container sets no command: the words
	// are arguments to the image's entrypoint, whatever that is.
	entrypoint bool
}

// runtimeBinaries are the programs that take a runtime's own flags.
var runtimeBinaries = map[string][]string{
	"llama.cpp":             {"llama-server", "llama-cli", "llama-completion", "server"},
	"triton":                {"tritonserver"},
	"openvino-model-server": {"ovms"},
	"tensorflow-serving":    {"tensorflow_model_server"},
}

// runtimeFlags are flags that name a model for one runtime only. They
// are too short or too generic to read in any command ("-m" is Python's
// module flag, curl's timeout and mkdir's mode): they are read after one
// of the runtime's binaries, or in the args of a container of that
// runtime that sets no command.
//
// The underscore spellings are how OpenVINO Model Server and TensorFlow
// Serving take the place their one model is read from, and --model-store
// is Triton's other name for --model-repository (KServe's Triton runtime
// uses it). Each runtime's --model_name is the name the model is served
// under and is left out.
var runtimeFlags = map[string][]string{
	"llama.cpp":             {"-m", "-hf", "-hfr", "--hf-repo", "-mu", "--model-url"},
	"triton":                {"--load-model", "--model-store"},
	"openvino-model-server": {"--model_path"},
	"tensorflow-serving":    {"--model_base_path"},
}

// runtimeFileFlags name the file of a repository model (llama.cpp's
// --hf-file); the value is recorded on the model the same command names.
var runtimeFileFlags = map[string][]string{
	"llama.cpp": {"-hff", "--hf-file"},
}

// runtimeSubcommands are "<binary> <subcommand> <model>" forms, read
// where a command starts.
var runtimeSubcommands = map[string][]struct{ binary, sub string }{
	"vllm":    {{"vllm", "serve"}},
	"llm-d":   {{"vllm", "serve"}}, // the llm-d images are vLLM builds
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

// entrypointServesFirstArgument matches the images whose entrypoint is
// "vllm serve", so that the first argument is the model: the images
// vLLM publishes (docs/deployment/docker.md). Other images the vLLM
// pattern matches are started with a whole command line in args
// ("python -m vllm.entrypoints.api_server ..."), where the first
// argument is a program.
var entrypointServesFirstArgument = regexp.MustCompile(`^(?:docker\.io/)?vllm/vllm-openai(?:-[a-z0-9]+)?(?:[:@]|$)`)

// revisionFlag pins the revision of a hub model (TGI, TEI, vLLM, Infinity).
const revisionFlag = "--revision"

// invocationModels returns the model claims of container c that
// argModels and envVarModels do not make. runtime is the runtime its
// image matched, or "". containerLocator is the path of the container.
// claimed are the claims already made for the container.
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
		// "*" is Triton's "load every model", and a glob anywhere else.
		if name == "" || name == "*" || seen[name+"\x00"+locator] {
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
		start := commandStart(w)
		// The runtime's own flags belong to the runtime's own program:
		// the one this command starts, or the image's entrypoint.
		// Args that begin with a program ("python3 -m http.server" on an
		// image without an entrypoint) are a command line of their own.
		ownProgram := runtime != "" && start < len(w) &&
			(contains(runtimeBinaries[runtime], path.Base(w[start])) ||
				(inv.entrypoint && start == 0 && strings.HasPrefix(w[0], "-")))
		// Words after a program that only prints them are text.
		prints := start < len(w) && textPrograms[path.Base(w[start])]
		for i := start; i < len(w); i++ {
			flag, joined, isJoined := strings.Cut(w[i], "=")
			isRuntimeFlag := ownProgram && contains(runtimeFlags[runtime], flag)
			// The configured allowlist was applied to the args list by
			// argModels; here it is applied to the words before it.
			isGlobalFlag := i < inv.argsFrom && !prints && cfg.IsModelArgFlag(flag)
			if !isRuntimeFlag && !isGlobalFlag {
				continue
			}
			if isJoined {
				if joined != "" && !inv.unresolved[i] && !strings.HasPrefix(joined, "-") {
					add(joined, inv.locator(i, i, flag+"="), map[string]string{"identity.argFlag": flag})
				}
			} else if v, ok := value(i + 1); ok {
				add(v, inv.locator(i, i+1, flag), map[string]string{"identity.argFlag": flag})
				i++
			}
		}
		// "<binary> <subcommand> <model>", where the command starts.
		for _, sc := range runtimeSubcommands[runtime] {
			if start+1 < len(w) && path.Base(w[start]) == sc.binary && w[start+1] == sc.sub {
				if v, ok := value(start + 2); ok {
					add(v, inv.locator(start, start+2, sc.binary+" "+sc.sub), map[string]string{"identity.command": sc.binary + " " + sc.sub})
				}
			}
		}
		// An image whose entrypoint serves its first argument.
		if inv.entrypoint && runtime == "vllm" && entrypointServesFirstArgument.MatchString(c.Image) && len(out) == first {
			if v, ok := value(0); ok && !isProgramWord(runtime, v) {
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

// commandWrappers are words that may stand before the program a simple
// command runs: shell keywords left at the head of a command by the
// script reader, and programs that run another program.
var commandWrappers = map[string]bool{
	"exec": true, "nohup": true, "time": true, "command": true, "env": true,
	"then": true, "do": true, "else": true, "elif": true, "if": true, "while": true, "until": true, "!": true,
}

// textPrograms print their arguments: a flag or a subcommand among them
// is text ("echo --model must be set").
var textPrograms = map[string]bool{"echo": true, "printf": true, "logger": true}

// durationWord matches the time limit "timeout" takes before its command.
var durationWord = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?[smhd]?$`)

// commandStart returns the index of the program a simple command runs,
// after wrappers and VAR=value assignments.
func commandStart(words []string) int {
	i := 0
	for i < len(words) {
		w := words[i]
		if commandWrappers[w] || isAssignment(w) {
			i++
			continue
		}
		if path.Base(w) == "timeout" {
			// timeout [options] <duration> <command>
			i++
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				i++
			}
			if i < len(words) && durationWord.MatchString(words[i]) {
				i++
			}
			continue
		}
		break
	}
	return i
}

// isAssignment reports whether w is a shell VAR=value word.
func isAssignment(w string) bool {
	name, _, ok := strings.Cut(w, "=")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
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

// isProgramWord reports whether word is a program or a subcommand and so
// not a model: a shell, an interpreter, or the runtime's own binary or
// subcommand.
func isProgramWord(runtime, word string) bool {
	base := path.Base(word)
	if isShell([]string{word}) || strings.HasPrefix(base, "python") || base == "sleep" || base == "env" {
		return true
	}
	for _, sc := range runtimeSubcommands[runtime] {
		if word == sc.sub || base == sc.binary {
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
// command followed by its args, or the script of a shell wrapper; and
// its post-start hook.
func containerInvocations(c corev1.Container, containerLocator string) []invocation {
	var out []invocation
	command := expandArgs(c.Command, c.Env)
	args := expandArgs(c.Args, c.Env)
	if script, field, idx, ok := shellScript(command.args, args.args); ok {
		// The container runs a shell: what it starts is in the script.
		out = append(out, scriptInvocations(script, fmt.Sprintf("%s.%s[%d]", containerLocator, field, idx))...)
	} else if !isShell(command.args) && len(command.args)+len(args.args) > 0 {
		// (A shell given a script file runs whatever the file says; its
		// arguments are not a command line this can read.)
		n := len(command.args)
		words := append(append([]string(nil), command.args...), args.args...)
		unresolved := make([]bool, len(words))
		for i := range words {
			if i < n {
				unresolved[i] = command.unresolved[i]
			} else {
				unresolved[i] = args.unresolved[i-n]
			}
		}
		at := func(i int) (string, int) {
			if i < n {
				return "command", i
			}
			return "args", i - n
		}
		out = append(out, invocation{
			words: words, unresolved: unresolved, argsFrom: n, entrypoint: n == 0,
			locator: func(i, j int, what string) string {
				fi, ii := at(i)
				fj, jj := at(j)
				switch {
				case i == j:
					return fmt.Sprintf("%s.%s[%d](%s)", containerLocator, fi, ii, what)
				case fi == fj:
					return fmt.Sprintf("%s.%s[%d %d](%s)", containerLocator, fi, ii, jj, what)
				default:
					return fmt.Sprintf("%s.%s[%d] %s[%d](%s)", containerLocator, fi, ii, fj, jj, what)
				}
			},
		})
	}
	if c.Lifecycle != nil && c.Lifecycle.PostStart != nil && c.Lifecycle.PostStart.Exec != nil {
		hook := c.Lifecycle.PostStart.Exec.Command
		base := containerLocator + ".lifecycle.postStart.exec.command"
		if script, _, idx, ok := shellScript(hook, nil); ok {
			out = append(out, scriptInvocations(script, fmt.Sprintf("%s[%d]", base, idx))...)
		} else if len(hook) > 0 && !isShell(hook) {
			// The kubelet does not expand $(VAR) in a hook's command: a
			// word with a "$" is whatever the program makes of it.
			unresolved := make([]bool, len(hook))
			for i, w := range hook {
				unresolved[i] = strings.Contains(w, "$")
			}
			out = append(out, invocation{
				words: hook, unresolved: unresolved, argsFrom: len(hook),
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
// started with a script ("sh -c <script>", "bash -euo pipefail -c
// <script>"), and returns the script with the field and index it was
// read from.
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
		if strings.HasPrefix(w, "--") {
			continue
		}
		if strings.Contains(w, "c") {
			i++
			if i < len(all) && all[i] == "--" {
				i++ // "bash -c -- <script>"
			}
			if i >= len(all) {
				return "", "", 0, false
			}
			if i < len(command) {
				return all[i], "command", i, true
			}
			return all[i], "args", i - len(command), true
		}
		if strings.HasSuffix(w, "o") {
			i++ // "-o pipefail": the option's name follows
		}
	}
	return "", "", 0, false
}

// scriptInvocations splits a shell script into its simple commands. It
// is a reader for the scripts deployment manifests carry ("vllm serve
// <model> --port 8000", a wait loop followed by "ollama pull <model>"),
// not a shell. A word with a variable, a command substitution, a glob or
// a brace expansion is marked unresolved and names nothing, as is one
// with an escaped "$"; a redirection and its target are dropped; the
// body of a here-document is skipped; an escaped quote inside double
// quotes does not end the string. Both branches of a conditional are read: the script does not
// say which one runs.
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
				words: w, unresolved: u, argsFrom: len(w),
				locator: func(_, _ int, what string) string {
					return fmt.Sprintf("%s(script: %s)", locator, what)
				},
			})
		}
		words, unresolved = nil, nil
	}
	r := []rune(script)
	// readWord reads the word that starts at r[i] (after blanks) without
	// adding it to the command, and returns it with the index after it.
	readWord := func(i int) (string, int) {
		for i < len(r) && (r[i] == ' ' || r[i] == '\t') {
			i++
		}
		var b strings.Builder
		for i < len(r) && !strings.ContainsRune(" \t\n;|&<>()", r[i]) {
			if r[i] == '\'' || r[i] == '"' {
				q := r[i]
				for i++; i < len(r) && r[i] != q; i++ {
					b.WriteRune(r[i])
				}
				i++
				continue
			}
			b.WriteRune(r[i])
			i++
		}
		return b.String(), i
	}
	for i := 0; i < len(r); i++ {
		ch := r[i]
		switch {
		case ch == '\\' && i+1 < len(r):
			i++
			if r[i] != '\n' { // a backslash-newline joins two lines
				if r[i] == '$' || r[i] == '`' {
					bad = true // a literal "$NAME" is not a model either
				}
				word.WriteRune(r[i])
				inWord = true
			}
		case ch == '\'' || ch == '"':
			inWord = true
			for i++; i < len(r) && r[i] != ch; i++ {
				if ch == '"' && r[i] == '\\' && i+1 < len(r) {
					i++ // \" does not end the string
					if r[i] == '$' || r[i] == '`' {
						bad = true
					}
					word.WriteRune(r[i])
					continue
				}
				if ch == '"' && (r[i] == '$' || r[i] == '`') {
					bad = true
				}
				// A Kubernetes $(VAR) the spec does not state is still
				// here as written, whatever the quoting: the kubelet
				// expands it before the shell sees the script.
				if r[i] == '$' && i+1 < len(r) && r[i+1] == '(' {
					bad = true
				}
				word.WriteRune(r[i])
			}
		case ch == '$' && i+1 < len(r) && r[i+1] == '(', ch == '`':
			// A command substitution is part of the word it stands in:
			// what follows it does not start a command.
			inWord, bad = true, true
			if ch == '`' {
				i++
				for i < len(r) && r[i] != '`' {
					i++
				}
			} else {
				depth := 0
				for ; i < len(r); i++ {
					if r[i] == '(' {
						depth++
					} else if r[i] == ')' {
						depth--
						if depth == 0 {
							break
						}
					}
				}
			}
			word.WriteString("$()")
		case ch == '#' && !inWord:
			for i < len(r) && r[i] != '\n' {
				i++
			}
			endCommand()
		case ch == '<' || ch == '>':
			// A redirection: a file descriptor number before it ("2>")
			// is part of it, not a word, and its target is not an
			// argument.
			if inWord && strings.Trim(word.String(), "0123456789") == "" {
				word.Reset()
				inWord, bad = false, false
			}
			endWord()
			heredoc := ch == '<' && i+1 < len(r) && r[i+1] == '<' && (i+2 >= len(r) || r[i+2] != '<')
			for i+1 < len(r) && (r[i+1] == '<' || r[i+1] == '>' || r[i+1] == '&' || r[i+1] == '-') {
				i++
			}
			target, next := readWord(i + 1)
			i = next - 1
			if heredoc && target != "" {
				// Skip to the line that holds only the delimiter.
				for i+1 < len(r) {
					for i+1 < len(r) && r[i+1] != '\n' {
						i++
					}
					if i+1 >= len(r) {
						break
					}
					i++ // the newline
					lineEnd := i + 1
					for lineEnd < len(r) && r[lineEnd] != '\n' {
						lineEnd++
					}
					if strings.TrimLeft(string(r[i+1:lineEnd]), "\t") == target {
						i = lineEnd - 1
						break
					}
				}
			}
		case (ch == '{' || ch == '}') && inWord:
			bad = true // a brace expansion: /models/{a,b}
			word.WriteRune(ch)
		case ch == '\n' || ch == ';' || ch == '|' || ch == '&' || ch == '(' || ch == ')' || ch == '{' || ch == '}':
			endCommand()
		case ch == ' ' || ch == '\t':
			endWord()
		default:
			if ch == '$' || ch == '*' || ch == '?' || ch == '[' || ch == ']' {
				bad = true // a variable or a glob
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
