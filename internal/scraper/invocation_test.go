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
	"reflect"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// hook is a post-start exec hook.
func hook(command ...string) *corev1.Lifecycle {
	return &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: command}}}
}

// podSpecModels scrapes a one-container pod spec with the default
// configuration and returns its model claims as "name|locator suffix"
// plus the properties of each, and the names of its data components.
func podSpecModels(t *testing.T, c corev1.Container, volumes ...corev1.Volume) (models []string, props map[string]map[string]string, data []string) {
	t.Helper()
	c.Name = "server"
	inputs := &BOMInputs{}
	(&InferenceSpecScraper{}).scrapePodSpec(inputs, &corev1.PodSpec{Containers: []corev1.Container{c}, Volumes: volumes}, nil, nil, DefaultV1Config())
	props = map[string]map[string]string{}
	for _, comp := range inputs.Components {
		switch comp.Type {
		case ComponentMLModel:
			if comp.Confidence != ConfidenceDeclared && comp.Evidence.Source != SourceEnvVar {
				t.Errorf("model %q: confidence %q", comp.Name, comp.Confidence)
			}
			if comp.Properties["identity.confidence"] != "claimed" || comp.Properties["container.name"] != "server" {
				t.Errorf("model %q: properties %v", comp.Name, comp.Properties)
			}
			models = append(models, comp.Name+"|"+strings.TrimPrefix(comp.Evidence.Locator, "spec.template.spec.containers[0]."))
			props[comp.Name] = comp.Properties
		case ComponentData:
			data = append(data, comp.Name+"@"+comp.Properties["volume.mountPath"])
		}
	}
	sort.Strings(models)
	return models, props, data
}

// Each case is an invocation taken from the runtime's own documentation
// or deployment chart (the source is named), and what a reader of the
// manifest would say the model is.
func TestInvocationModels_DocumentedInvocations(t *testing.T) {
	const vllm, llama, ollama = "vllm/vllm-openai:latest", "ghcr.io/ggml-org/llama.cpp:server", "ollama/ollama:0.20.6"
	const tei = "ghcr.io/huggingface/text-embeddings-inference:cuda-1.10"
	for _, tc := range []struct {
		name string
		c    corev1.Container
		want []string
		// wantProps are properties the single model must carry.
		wantProps map[string]string
	}{
		{"vLLM docker.md: model as the image's first argument",
			corev1.Container{Image: vllm, Args: []string{"meta-llama/Llama-3.1-8B-Instruct"}},
			[]string{"meta-llama/Llama-3.1-8B-Instruct|args[0](first argument)"},
			map[string]string{"identity.command": "entrypoint"}},
		{"vLLM k8s.md: sh -c with the command line in args",
			corev1.Container{Image: vllm, Command: []string{"/bin/sh", "-c"}, Args: []string{"vllm serve meta-llama/Llama-3.2-1B-Instruct"}},
			[]string{"meta-llama/Llama-3.2-1B-Instruct|args[0](script: vllm serve)"},
			map[string]string{"identity.command": "vllm serve"}},
		{"vLLM k8s.md: sh -c with flags after the model",
			corev1.Container{Image: vllm, Command: []string{"/bin/sh", "-c"}, Args: []string{"vllm serve mistralai/Mistral-7B-Instruct-v0.3 --trust-remote-code --enable-chunked-prefill --max-num-batched-tokens 1024"}},
			[]string{"mistralai/Mistral-7B-Instruct-v0.3|args[0](script: vllm serve)"}, nil},
		{"production-stack chart: vllm serve in the command",
			corev1.Container{Image: vllm, Command: []string{"vllm", "serve", "meta-llama/Llama-3.1-8B-Instruct", "--host", "0.0.0.0", "--port", "8000"}},
			[]string{"meta-llama/Llama-3.1-8B-Instruct|command[0 2](vllm serve)"}, nil},
		{"production-stack chart, lmcache image: absolute path to vllm",
			corev1.Container{Image: "lmcache/vllm-openai:latest", Command: []string{"/opt/venv/bin/vllm", "serve", "Qwen/Qwen3-0.6B"}},
			[]string{"Qwen/Qwen3-0.6B|command[0 2](vllm serve)"}, nil},
		{"vLLM: --model in args is unchanged",
			corev1.Container{Image: vllm, Args: []string{"--model", "mistralai/Mistral-7B-Instruct-v0.3"}},
			[]string{"mistralai/Mistral-7B-Instruct-v0.3|args[0 1](--model)"}, nil},
		{"vLLM: --model inside a shell script",
			corev1.Container{Image: vllm, Command: []string{"bash", "-c", "python3 -m vllm.entrypoints.openai.api_server --model Qwen/Qwen3-0.6B --port 8000"}},
			[]string{"Qwen/Qwen3-0.6B|command[2](script: --model)"}, nil},
		{"llama.cpp docker.md: -m with a path",
			corev1.Container{Image: llama, Args: []string{"-m", "/models/7B/ggml-model-q4_0.gguf", "--port", "8080", "--host", "0.0.0.0", "-n", "512"}},
			[]string{"/models/7B/ggml-model-q4_0.gguf|args[0 1](-m)"},
			map[string]string{"identity.argFlag": "-m"}},
		{"llama.cpp server README: -hf",
			corev1.Container{Image: llama, Args: []string{"-hf", "ggml-org/gemma-3-1b-it-GGUF", "--host", "0.0.0.0"}},
			[]string{"ggml-org/gemma-3-1b-it-GGUF|args[0 1](-hf)"}, nil},
		{"llama.cpp server README: --hf-repo with --hf-file",
			corev1.Container{Image: llama, Args: []string{"--hf-repo", "TheBloke/TinyLlama-1.1B-Chat-v1.0-GGUF", "--hf-file", "tinyllama-1.1b-chat-v1.0.Q4_0.gguf"}},
			[]string{"TheBloke/TinyLlama-1.1B-Chat-v1.0-GGUF|args[0 1](--hf-repo)"},
			map[string]string{"model.file": "tinyllama-1.1b-chat-v1.0.Q4_0.gguf"}},
		{"llama.cpp server README: LLAMA_ARG_HF_REPO",
			corev1.Container{Image: llama, Env: []corev1.EnvVar{{Name: "LLAMA_ARG_HF_REPO", Value: "ggml-org/gemma-3-1b-it-GGUF"}}},
			[]string{"ggml-org/gemma-3-1b-it-GGUF|env[0](LLAMA_ARG_HF_REPO)"}, nil},
		{"TGI launcher reference: MODEL_ID",
			corev1.Container{Image: "ghcr.io/huggingface/text-generation-inference:3.3.5", Env: []corev1.EnvVar{{Name: "MODEL_ID", Value: "meta-llama/Meta-Llama-3.1-8B-Instruct"}}},
			[]string{"meta-llama/Meta-Llama-3.1-8B-Instruct|env[0](MODEL_ID)"}, nil},
		{"TEI README: --model-id with --revision",
			corev1.Container{Image: tei, Args: []string{"--model-id", "sentence-transformers/all-MiniLM-L6-v2", "--revision", "1110a243fdf4706b3f48f1d95db1a4f5529b4d41"}},
			[]string{"sentence-transformers/all-MiniLM-L6-v2|args[0 1](--model-id)"},
			map[string]string{"model.revision": "1110a243fdf4706b3f48f1d95db1a4f5529b4d41"}},
		{"ollama-helm chart: pull in a post-start hook after a wait loop",
			corev1.Container{Image: ollama, Lifecycle: hook("/bin/sh", "-c", "while ! /bin/ollama ps > /dev/null 2>&1; do\n  sleep 5\ndone\n/bin/ollama pull llama3.2\n/bin/ollama pull nomic-embed-text\n")},
			[]string{
				"llama3.2|lifecycle.postStart.exec.command[2](script: ollama pull)",
				"nomic-embed-text|lifecycle.postStart.exec.command[2](script: ollama pull)",
			}, nil},
		{"Ollama: run in a hook without a shell",
			corev1.Container{Image: ollama, Lifecycle: hook("ollama", "run", "tinyllama")},
			[]string{"tinyllama|lifecycle.postStart.exec.command[0 2](ollama run)"}, nil},
		{"Ollama: serve and pull in one shell command",
			corev1.Container{Image: ollama, Command: []string{"/bin/sh", "-c", "ollama serve & sleep 5; ollama pull tinyllama; wait"}},
			[]string{"tinyllama|command[2](script: ollama pull)"}, nil},
		{"Triton README: --load-model beside the repository",
			corev1.Container{Image: "nvcr.io/nvidia/tritonserver:26.12-py3", Command: []string{"tritonserver"}, Args: []string{"--model-repository=/models", "--model-control-mode", "explicit", "--load-model", "densenet_onnx"}},
			[]string{"/models|args[0](--model-repository=)", "densenet_onnx|args[3 4](--load-model)"}, nil},
		{"OpenVINO Model Server using_cloud_storage.md: --model_path after the image",
			corev1.Container{Image: "openvino/model_server:latest", Args: []string{"--model_path", "gs://bucket/model_path", "--model_name", "gs_model", "--port", "9001"}},
			[]string{"gs://bucket/model_path|args[0 1](--model_path)"}, map[string]string{"identity.argFlag": "--model_path"}},
		{"OpenVINO Model Server: the binary as the command, joined flag",
			corev1.Container{Image: "openvino/model_server:2026.4.1", Command: []string{"/ovms/bin/ovms"}, Args: []string{"--model_name=resnet", "--model_path=/models/resnet", "--port=9000"}},
			[]string{"/models/resnet|args[1](--model_path=)"}, nil},
		{"KServe kserve-tensorflow-serving runtime: --model_base_path",
			corev1.Container{Image: "tensorflow/serving:2.14.1", Command: []string{"/usr/bin/tensorflow_model_server"},
				Args: []string{"--model_name=resnet", "--port=9000", "--rest_api_port=8080", "--model_base_path=/mnt/models", "--rest_api_timeout_in_ms=60000"}},
			[]string{"/mnt/models|args[3](--model_base_path=)"}, nil},
		{"TensorFlow Serving: flags passed through the image's entrypoint",
			corev1.Container{Image: "tensorflow/serving:2.14.1-gpu", Args: []string{"--model_name=resnet", "--model_base_path=gs://bucket/resnet"}},
			[]string{"gs://bucket/resnet|args[1](--model_base_path=)"}, nil},
		{"KServe kserve-tritonserver runtime: --model-store, the binary in args",
			corev1.Container{Image: "nvcr.io/nvidia/tritonserver:26.12-py3", Args: []string{"tritonserver", "--model-store=/mnt/models", "--grpc-port=9000", "--http-port=8080"}},
			[]string{"/mnt/models|args[1](--model-store=)"}, nil},
		// Shapes found in review of the first version of this reader.
		{"devrel-demos gradio-chat-gke: a full command line in args keeps its one model",
			corev1.Container{Image: "us-docker.pkg.dev/vertex-ai/vertex-vision-model-garden-dockers/pytorch-vllm-serve:x",
				Args: []string{"python", "-m", "vllm.entrypoints.api_server", "--host=0.0.0.0", "--port=8000", "--model=google/gemma-3-12b-it"}},
			[]string{"google/gemma-3-12b-it|args[5](--model=)"}, nil},
		{"vLLM's own image: --model in args names the model once",
			corev1.Container{Image: vllm, Args: []string{"--model=org/model", "--port=8000"}},
			[]string{"org/model|args[0](--model=)"}, nil},
		{"bash -euo pipefail -c",
			corev1.Container{Image: vllm, Command: []string{"bash", "-euo", "pipefail", "-c", "vllm serve org/model"}},
			[]string{"org/model|command[4](script: vllm serve)"}, nil},
		{"exec and an assignment before the program",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "HF_HOME=/cache exec vllm serve org/model --port 8000"}},
			[]string{"org/model|command[2](script: vllm serve)"}, nil},
		{"a redirection after the model",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "ollama serve & ollama pull llama3.2>/dev/null 2>&1"}},
			[]string{"llama3.2|command[2](script: ollama pull)"}, nil},
		{"a fallback after ||",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "ollama pull tinyllama || echo ollama pull failed"}},
			[]string{"tinyllama|command[2](script: ollama pull)"}, nil},
		{"both branches of a conditional are read",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "if [ -d /models/m ]; then vllm serve /models/m; else vllm serve org/m; fi"}},
			[]string{"/models/m|command[2](script: vllm serve)", "org/m|command[2](script: vllm serve)"}, nil},
		{"llama.cpp binary in a script, after other commands that use -m",
			corev1.Container{Image: llama, Command: []string{"sh", "-c", "curl -m 5 -sf http://minio:9000/a.gguf -o /models/a.gguf && /app/llama-server -m /models/a.gguf"}},
			[]string{"/models/a.gguf|command[2](script: -m)"}, nil},
		{"llama.cpp binary as the command, flags in args",
			corev1.Container{Image: llama, Command: []string{"/app/llama-server"}, Args: []string{"-m", "/models/a.gguf"}},
			[]string{"/models/a.gguf|args[0 1](-m)"}, nil},
		// Second round of review: shapes from published manifests.
		{"escaped JSON in an assignment before the server (openshift-psap inference-playbooks)",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", `export KV_TRANSFER_CONFIG="{\"kv_connector\":\"NixlConnector\",\"kv_role\":\"kv_both\"}"` + "\nvllm serve RedHatAI/GLM-5.3-NVFP4 --port 8000"}},
			[]string{"RedHatAI/GLM-5.3-NVFP4|command[2](script: vllm serve)"}, nil},
		{"bash -c -- with the script in args (vllm-project/tpu-inference)",
			corev1.Container{Image: vllm, Command: []string{"/bin/bash", "-c", "--"}, Args: []string{"vllm serve org/model --port 8000"}},
			[]string{"org/model|args[0](script: vllm serve)"}, nil},
		{"vllm serve in an llm-d image (llm-d-inference-sim)",
			corev1.Container{Image: "ghcr.io/llm-d/llm-d-cuda:v0.8.0", Command: []string{"vllm", "serve", "org/model"}},
			[]string{"org/model|command[0 2](vllm serve)"}, nil},
		{"timeout before the command in a hook",
			corev1.Container{Image: ollama, Lifecycle: hook("sh", "-c", "timeout 900 ollama run qwen3.8")},
			[]string{"qwen3.8|lifecycle.postStart.exec.command[2](script: ollama run)"}, nil},
		{"a Kubernetes variable the spec states, single-quoted in a script",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "vllm serve '$(MODEL_REF)'"}, Env: []corev1.EnvVar{{Name: "MODEL_REF", Value: "org/model"}}},
			[]string{"org/model|command[2](script: vllm serve)"}, nil},
		{"a quoted bracket is a literal",
			corev1.Container{Image: llama, Command: []string{"sh", "-c", "/app/llama-server -m '/models/model[v2].gguf'"}},
			[]string{"/models/model[v2].gguf|command[2](script: -m)"}, nil},
		{"Triton: a named model beside the wildcard-free form",
			corev1.Container{Image: "nvcr.io/nvidia/tritonserver:26.12-py3", Command: []string{"tritonserver"}, Args: []string{"--load-model=densenet_onnx"}},
			[]string{"densenet_onnx|args[0](--load-model=)"}, nil},
		{"a here-string is one word, not a here-document",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "cat <<< 'vllm serve org/example'\nvllm serve org/real"}},
			[]string{"org/real|command[2](script: vllm serve)"}, nil},
		{"a here-document followed by the real command",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "cat > /tmp/cfg <<EOF\nvllm serve org/example\nEOF\nvllm serve org/real"}},
			[]string{"org/real|command[2](script: vllm serve)"}, nil},
		{"LocalAI README: local-ai run",
			corev1.Container{Image: "localai/localai:latest", Command: []string{"local-ai", "run", "gemma-4-e2b-it-qat-q4_0"}},
			[]string{"gemma-4-e2b-it-qat-q4_0|command[0 2](local-ai run)"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, props, _ := podSpecModels(t, tc.c)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models:\n  got  %q\n  want %q", got, tc.want)
			}
			if tc.wantProps != nil {
				name := strings.SplitN(tc.want[0], "|", 2)[0]
				for k, v := range tc.wantProps {
					if props[name][k] != v {
						t.Errorf("%s = %q, want %q (all: %v)", k, props[name][k], v, props[name])
					}
				}
			}
		})
	}
}

// Conservative detection: a form that only looks like one of the above
// names no model.
func TestInvocationModels_NamesNothing(t *testing.T) {
	const vllm, llama, ollama = "vllm/vllm-openai:latest", "ghcr.io/ggml-org/llama.cpp:server", "ollama/ollama:0.20.6"
	for _, tc := range []struct {
		name string
		c    corev1.Container
	}{
		{"-m is Python's module flag outside llama.cpp",
			corev1.Container{Image: vllm, Command: []string{"python3", "-m", "vllm.entrypoints.openai.api_server"}}},
		{"-m in an unrecognised image",
			corev1.Container{Image: "example.com/tool:1", Args: []string{"-m", "/models/x.gguf"}}},
		{"vllm serve in an unrecognised image",
			corev1.Container{Image: "example.com/tool:1", Command: []string{"vllm", "serve", "org/model"}}},
		{"first argument of an image that is not vLLM",
			corev1.Container{Image: llama, Args: []string{"org/model"}}},
		{"vLLM: first argument is the subcommand word, not a model",
			corev1.Container{Image: vllm, Args: []string{"serve", "--config", "/etc/vllm.yaml"}}},
		{"vLLM: first argument is a flag",
			corev1.Container{Image: vllm, Args: []string{"--port", "8000"}}},
		{"vLLM: a command is set, so args are not the entrypoint's",
			corev1.Container{Image: vllm, Command: []string{"/entrypoint.sh"}, Args: []string{"org/model"}}},
		{"vllm serve with nothing after it",
			corev1.Container{Image: vllm, Command: []string{"vllm", "serve"}}},
		{"vllm serve followed by a flag",
			corev1.Container{Image: vllm, Command: []string{"vllm", "serve", "--config", "/etc/vllm.yaml"}}},
		{"shell variable for the model",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "vllm serve $MODEL --port 8000"}}},
		{"shell variable in double quotes",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", `vllm serve "${MODEL}"`}}},
		{"command substitution for the model",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "ollama pull $(cat /etc/model)"}}},
		{"Kubernetes variable the spec does not state",
			corev1.Container{Image: vllm, Command: []string{"vllm", "serve", "$(MODEL)"}}},
		{"shell given a script file, not a script",
			corev1.Container{Image: vllm, Command: []string{"sh", "/start.sh", "vllm", "serve", "org/model"}}},
		{"the model in a comment",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "ollama serve # ollama pull tinyllama"}}},
		{"ollama list, ps and serve name nothing",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "ollama serve & ollama ps; ollama list"}}},
		{"ollama pull in an image that is not Ollama",
			corev1.Container{Image: "example.com/tool:1", Lifecycle: hook("ollama", "pull", "tinyllama")}},
		{"llama.cpp: -m with no value",
			corev1.Container{Image: llama, Args: []string{"--host", "0.0.0.0", "-m"}}},
		{"llama.cpp: -hf followed by a flag",
			corev1.Container{Image: llama, Args: []string{"-hf", "--verbose"}}},
		{"--revision with no model",
			corev1.Container{Image: vllm, Args: []string{"--revision", "main"}}},
		// Found in review of the first version of this reader, each from a
		// published manifest or a shape common in them.
		{"vLLM pattern, image whose args are a full command line (Model Garden pytorch-vllm-serve)",
			corev1.Container{Image: "us-docker.pkg.dev/vertex-ai/vertex-vision-model-garden-dockers/pytorch-vllm-serve:x", Args: []string{"python", "-m", "vllm.entrypoints.api_server"}}},
		{"vLLM pattern, another image: the first argument is a shell",
			corev1.Container{Image: "rocm/vllm:latest", Args: []string{"/bin/bash", "-c", "sleep infinity"}}},
		{"vLLM pattern, another image: the first argument is a program",
			corev1.Container{Image: "rocm/vllm:latest", Args: []string{"sleep", "infinity"}}},
		{"vLLM pattern, another image: its entrypoint is not known to serve its first argument",
			corev1.Container{Image: "rocm/vllm:latest", Args: []string{"org/model"}}},
		{"a shell given a script file: flags after it are the file's business",
			corev1.Container{Image: vllm, Command: []string{"sh", "/start.sh", "--model", "org/model"}}},
		{"a hook that runs a script file with flags",
			corev1.Container{Image: vllm, Args: []string{"--port", "8000"}, Lifecycle: hook("sh", "/warm.sh", "--model", "org/model")}},
		{"vLLM's own image: the first argument is an interpreter",
			corev1.Container{Image: vllm, Args: []string{"python3", "-m", "vllm.entrypoints.openai.api_server"}}},
		{"llama.cpp: -m of another command in the script",
			corev1.Container{Image: llama, Command: []string{"sh", "-c", "curl -m 5 http://minio:9000; mkdir -p -m 755 /models; grep -m 1 MemTotal /proc/meminfo"}}},
		{"llama.cpp: python -m in the script",
			corev1.Container{Image: llama, Command: []string{"sh", "-c", "python3 -m pip install huggingface_hub"}}},
		{"llama.cpp: -m of a hook's command",
			corev1.Container{Image: llama, Args: []string{"--host", "0.0.0.0"}, Lifecycle: hook("curl", "-m", "5", "http://localhost:8080/health")}},
		{"llama.cpp: -m is Python's module flag in its image too",
			corev1.Container{Image: llama, Command: []string{"python3", "-m", "http.server"}}},
		{"the subcommand in unquoted echo text",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "echo ollama pull failed"}}},
		{"the subcommand as an argument of another program",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "xargs -n1 ollama pull < /etc/models.txt"}}},
		{"a redirection where the model would be",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "vllm serve 2>&1 | tee /tmp/log"}}},
		{"Kubernetes variable in a hook without a shell",
			corev1.Container{Image: ollama, Lifecycle: hook("ollama", "pull", "$(MODEL)")}},
		{"the body of a here-document",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "cat > /tmp/README <<'EOF'\nvllm serve org/example\nEOF\nsleep 1"}}},
		{"a brace expansion",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "vllm serve /models/{a,b}"}}},
		// Second round of review.
		{"an escaped quote inside double quotes",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", `echo "model \"x\" missing (ollama pull failed)"`}}},
		{"escaped JSON, then echo text that looks like a pull",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", `curl -d "{\"name\":\"llama3\"}" http://localhost:11434/api/pull || echo "warm-up failed; ollama pull manually"`}}},
		{"llama.cpp: args are a full command line, python -m",
			corev1.Container{Image: llama, Args: []string{"python3", "-m", "http.server"}}},
		{"llama.cpp: args are a full command line, curl -m",
			corev1.Container{Image: llama, Args: []string{"curl", "-m", "5", "http://minio:9000"}}},
		{"an allowlisted flag in unquoted echo text",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "echo --model must be set"}}},
		{"an allowlisted flag after echo as the command",
			corev1.Container{Image: vllm, Command: []string{"echo", "--model", "must", "be", "set"}}},
		{"echo text after a command substitution",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "echo $(date) ollama pull failed"}}},
		{"echo text after a backtick substitution",
			corev1.Container{Image: ollama, Command: []string{"sh", "-c", "echo `date` ollama pull failed"}}},
		{"an escaped shell variable",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", `vllm serve \$MODEL`}}},
		{"--model_path in an unrecognised image",
			corev1.Container{Image: "example.com/tool:1", Args: []string{"--model_path", "/models/resnet"}}},
		{"--model_path is OpenVINO Model Server's flag, not vLLM's",
			corev1.Container{Image: vllm, Args: []string{"--model_path", "/models/resnet"}}},
		{"--model_base_path is TensorFlow Serving's flag, not OpenVINO Model Server's",
			corev1.Container{Image: "openvino/model_server:latest", Args: []string{"--model_base_path=/models/resnet"}}},
		{"OpenVINO Model Server: --model_name alone is the served name",
			corev1.Container{Image: "openvino/model_server:latest", Args: []string{"--model_name", "resnet", "--config_path", "/config/config.json"}}},
		{"OpenVINO Model Server: --model_path after another program",
			corev1.Container{Image: "openvino/model_server:latest", Command: []string{"python3", "convert.py"}, Args: []string{"--model_path", "/models/resnet"}}},
		{"TensorFlow Serving: --model_base_path from a variable the spec does not state",
			corev1.Container{Image: "tensorflow/serving:2.14.1", Args: []string{"--model_base_path=$(MODEL_DIR)"}}},
		{"--model-store in a TorchServe container is a directory of archives",
			corev1.Container{Image: "pytorch/torchserve:0.12.0-cpu", Command: []string{"torchserve"}, Args: []string{"--start", "--model-store", "/home/model-server/model-store"}}},
		{"Triton: load every model, joined",
			corev1.Container{Image: "nvcr.io/nvidia/tritonserver:26.12-py3", Command: []string{"tritonserver"}, Args: []string{"--model-control-mode=explicit", "--load-model=*"}}},
		{"Triton: load every model, as the next argument",
			corev1.Container{Image: "nvcr.io/nvidia/tritonserver:26.12-py3", Command: []string{"tritonserver"}, Args: []string{"--load-model", "*"}}},
		{"an unquoted bracket glob",
			corev1.Container{Image: llama, Command: []string{"sh", "-c", "/app/llama-server -m /models/model-Q[45]_K_M.gguf"}}},
		{"a Kubernetes variable from a ConfigMap, single-quoted in a script",
			corev1.Container{Image: vllm, Command: []string{"sh", "-c", "vllm serve '$(MODEL_REF)'"},
				Env: []corev1.EnvVar{{Name: "MODEL_REF", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: "model"}}}}}},
		{"a hook that runs a shell with a script file",
			corev1.Container{Image: ollama, Lifecycle: hook("sh", "/pull.sh", "ollama", "pull", "tinyllama")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, _, _ := podSpecModels(t, tc.c); len(got) != 0 {
				t.Fatalf("models %q, want none", got)
			}
		})
	}
}

// MODEL_ID names the model for the Hugging Face servers only, and not a
// second time when the args already name it through that variable.
func TestInvocationModels_ModelIDVariable(t *testing.T) {
	const tgi = "ghcr.io/huggingface/text-generation-inference:3.3.5"
	env := []corev1.EnvVar{{Name: "MODEL_ID", Value: "org/model"}}
	for _, tc := range []struct {
		name string
		c    corev1.Container
		want []string
	}{
		{"TGI: the variable alone", corev1.Container{Image: tgi, Env: env}, []string{"org/model|env[0](MODEL_ID)"}},
		{"TGI: args refer to the variable", corev1.Container{Image: tgi, Env: env, Args: []string{"--model-id", "$(MODEL_ID)"}}, []string{"org/model|args[0 1](--model-id)"}},
		{"TGI: args name another model", corev1.Container{Image: tgi, Env: env, Args: []string{"--model-id", "org/other"}},
			[]string{"org/model|env[0](MODEL_ID)", "org/other|args[0 1](--model-id)"}},
		{"vLLM: an ordinary variable", corev1.Container{Image: "vllm/vllm-openai:latest", Env: env}, nil},
		{"unrecognised image", corev1.Container{Image: "example.com/tool:1", Env: env}, nil},
		{"TGI: value refers to a variable the spec does not state", corev1.Container{Image: tgi, Env: []corev1.EnvVar{{Name: "MODEL_ID", Value: "$(FROM_ELSEWHERE)"}}}, nil},
		{"TGI: value not stated in the spec", corev1.Container{Image: tgi, Env: []corev1.EnvVar{{Name: "MODEL_ID",
			ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: "model"}}}}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, _, _ := podSpecModels(t, tc.c); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models %q, want %q", got, tc.want)
			}
		})
	}
}

// A Kubernetes variable the spec states is expanded in the command as it
// is in args, and the claim says nothing it cannot back.
func TestInvocationModels_ExpandsStatedVariables(t *testing.T) {
	c := corev1.Container{
		Image:   "vllm/vllm-openai:latest",
		Command: []string{"vllm", "serve", "$(MODEL)"},
		Env:     []corev1.EnvVar{{Name: "MODEL", Value: "org/model"}},
	}
	got, _, _ := podSpecModels(t, c)
	if want := []string{"org/model|command[0 2](vllm serve)"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models %q, want %q", got, want)
	}
}

// A revision is recorded only when it is clear which model it belongs to.
func TestInvocationModels_RevisionNeedsOneModel(t *testing.T) {
	c := corev1.Container{
		Image: "nvcr.io/nvidia/tritonserver:26.12-py3",
		Args:  []string{"--load-model", "a", "--load-model", "b", "--revision", "main"},
	}
	_, props, _ := podSpecModels(t, c)
	for name, p := range props {
		if p["model.revision"] != "" {
			t.Errorf("model %q got revision %q with two models on the command line", name, p["model.revision"])
		}
	}
	if len(props) != 2 {
		t.Fatalf("models %v, want a and b", props)
	}
}

// A volume mounted where one runtime keeps its models is recorded for
// that runtime and no other.
func TestRuntimeModelPaths(t *testing.T) {
	vol := corev1.Volume{Name: "store", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "weights"}}}
	for _, tc := range []struct {
		name, image, path string
		want              []string
	}{
		{"Ollama store", "ollama/ollama:0.20.6", "/root/.ollama", []string{"weights@/root/.ollama"}},
		{"Ollama store subdirectory", "ollama/ollama:0.20.6", "/root/.ollama/models", []string{"weights@/root/.ollama/models"}},
		{"TGI cache", "ghcr.io/huggingface/text-generation-inference:3.3.5", "/data", []string{"weights@/data"}},
		{"TEI cache", "ghcr.io/huggingface/text-embeddings-inference:cuda-1.10", "/data", []string{"weights@/data"}},
		{"/data under vLLM is not a model path", "vllm/vllm-openai:latest", "/data", nil},
		{"/data in an unrecognised image", "example.com/tool:1", "/data", nil},
		{"/root/.ollama-backup is another directory", "ollama/ollama:0.20.6", "/root/.ollama-backup", nil},
		{"the configured paths still apply to every runtime", "vllm/vllm-openai:latest", "/models", []string{"weights@/models"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := corev1.Container{Image: tc.image, VolumeMounts: []corev1.VolumeMount{{Name: "store", MountPath: tc.path}}}
			if _, _, got := podSpecModels(t, c, vol); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("data components %q, want %q", got, tc.want)
			}
		})
	}
}

// Ollama is told where its store is with OLLAMA_MODELS: the volume that
// holds that directory is its model volume.
func TestRuntimeModelPaths_OllamaModelsVariable(t *testing.T) {
	vol := corev1.Volume{Name: "store", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "weights"}}}
	env := func(v string) []corev1.EnvVar { return []corev1.EnvVar{{Name: "OLLAMA_MODELS", Value: v}} }
	for _, tc := range []struct {
		name, image, path string
		env               []corev1.EnvVar
		want              []string
	}{
		{"the store directory is on the volume", "ollama/ollama:0.20.6", "/ollama", env("/ollama/models"), []string{"weights@/ollama"}},
		{"the volume is the store directory", "ollama/ollama:0.20.6", "/ollama/models", env("/ollama/models/"), []string{"weights@/ollama/models"}},
		{"another volume", "ollama/ollama:0.20.6", "/cache", env("/ollama/models"), nil},
		{"a path that only starts the same", "ollama/ollama:0.20.6", "/ollama", env("/ollama-models"), nil},
		{"the root filesystem is not a model volume", "ollama/ollama:0.20.6", "/", env("/ollama/models"), nil},
		{"the variable in another runtime's container", "vllm/vllm-openai:latest", "/ollama", env("/ollama/models"), nil},
		{"a value the spec does not state", "ollama/ollama:0.20.6", "/ollama", []corev1.EnvVar{{Name: "OLLAMA_MODELS",
			ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: "dir"}}}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := corev1.Container{Image: tc.image, Env: tc.env, VolumeMounts: []corev1.VolumeMount{{Name: "store", MountPath: tc.path}}}
			if _, _, got := podSpecModels(t, c, vol); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("data components %q, want %q", got, tc.want)
			}
		})
	}
}

// A shell is read only when it is given its script inline.
func TestShellScript(t *testing.T) {
	for _, tc := range []struct {
		command, args []string
		script, field string
		idx           int
		ok            bool
	}{
		{[]string{"sh", "-c", "a b"}, nil, "a b", "command", 2, true},
		{[]string{"/bin/bash", "-ec", "a b"}, nil, "a b", "command", 2, true},
		{[]string{"bash", "-e", "-c", "a b"}, nil, "a b", "command", 3, true},
		{[]string{"/bin/sh", "-c"}, []string{"a b", "ignored"}, "a b", "args", 0, true},
		{[]string{"sh", "-e", "a b"}, nil, "", "", 0, false}, // -e takes no script: "a b" is a file name
		{[]string{"sh", "/start.sh", "-c", "a"}, nil, "", "", 0, false},
		{[]string{"sh", "-c"}, nil, "", "", 0, false},
		{[]string{"sh"}, nil, "", "", 0, false},
		{[]string{"python3", "-c", "print(1)"}, nil, "", "", 0, false},
		{nil, []string{"sh", "-c", "a"}, "", "", 0, false},
	} {
		script, field, idx, ok := shellScript(tc.command, tc.args)
		if script != tc.script || field != tc.field || idx != tc.idx || ok != tc.ok {
			t.Errorf("shellScript(%q, %q) = %q, %q, %d, %v; want %q, %q, %d, %v", tc.command, tc.args, script, field, idx, ok, tc.script, tc.field, tc.idx, tc.ok)
		}
	}
}

// The script reader splits on what ends a simple command and marks a
// word it cannot read as plain text.
func TestScriptInvocations(t *testing.T) {
	for _, tc := range []struct {
		script     string
		want       [][]string
		unresolved []string
	}{
		{"vllm serve org/model --port 8000", [][]string{{"vllm", "serve", "org/model", "--port", "8000"}}, nil},
		{"a b; c d && e || f | g", [][]string{{"a", "b"}, {"c", "d"}, {"e"}, {"f"}, {"g"}}, nil},
		{"a \\\n  b\nc", [][]string{{"a", "b"}, {"c"}}, nil},
		{`a 'b c' "d e"`, [][]string{{"a", "b c", "d e"}}, nil},
		{"a # b c\nd", [][]string{{"a"}, {"d"}}, nil},
		{"a $B '$C' \"$D\" e*", [][]string{{"a", "$B", "$C", "$D", "e*"}}, []string{"$B", "$D", "e*"}},
		{"while ! x; do\n  y\ndone", [][]string{{"while", "!", "x"}, {"do"}, {"y"}, {"done"}}, nil},
		{"", nil, nil},
	} {
		var got [][]string
		var unresolved []string
		for _, inv := range scriptInvocations(tc.script, "loc") {
			got = append(got, inv.words)
			for i, u := range inv.unresolved {
				if u {
					unresolved = append(unresolved, inv.words[i])
				}
			}
		}
		if !reflect.DeepEqual(got, tc.want) || !reflect.DeepEqual(unresolved, tc.unresolved) {
			t.Errorf("%q:\n  got  %q unresolved %q\n  want %q unresolved %q", tc.script, got, unresolved, tc.want, tc.unresolved)
		}
	}
}
