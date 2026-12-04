# Third-party notices

InferCrane is distributed under the Apache License 2.0. The release binary and optional
integration workflows also rely on third-party software under their own licenses.

The authoritative machine-readable inventory for each release is the SPDX SBOM
published beside that release. Every CLI archive also contains a generated
`THIRD_PARTY_LICENSES/` directory with the license, copyright, and attribution files
for the exact Go packages linked into that binary. The container retains the native
license directories installed by Debian, Python packages, AWS CLI, and Google Cloud
CLI and adds InferCrane's license materials under `/usr/share/licenses/infercrane`.
Source distributions retain dependency metadata in `go.mod`, `go.sum`, and the
separate module manifests under `integrations/` and `sdk/`.

Notable components used by the core binary include:

| Component | License | Source |
| --- | --- | --- |
| Cobra | Apache-2.0 | https://github.com/spf13/cobra |
| pgx | MIT | https://github.com/jackc/pgx |
| yaml.v3 | Apache-2.0 and MIT | https://github.com/go-yaml/yaml |

The table is an orientation aid, not a substitute for the generated release-specific
license bundle or component-native notices.

Optional runtimes, providers, command-line tools, and services such as vLLM,
SGLang, vLLM Router, SkyPilot, AWS, Google Cloud, Kubernetes, LiteLLM, OpenRouter,
and Terraform are separate works. They are not relicensed by InferCrane. Operators
must follow the terms that apply to the exact components and services they choose.

See [docs/dependencies.md](docs/dependencies.md) for the maintained dependency and
integration ownership matrix.

## Data in this repository

| Data | Files | License | Source |
| --- | --- | --- | --- |
| GSM8K, 500 items of the test split | `tools/poc-modal/right-size-demo-2026-11-28/requests.jsonl` (questions) and `grades.jsonl` (final answers) | MIT | https://github.com/openai/grade-school-math |
| GSM8K, 500 items of the test split, and MMLU, 500 items of the test split | `examples/evaluation/gsm8k-mmlu-1000.task-set.json` and its first 200 items, `examples/evaluation/gsm8k-mmlu-200.task-set.json` | MIT | https://huggingface.co/datasets/openai/gsm8k and https://huggingface.co/datasets/cais/mmlu (revisions in `examples/evaluation/README.md`) |

The GSM8K and MMLU items are copied verbatim, with an instruction placed before each question and
the gold answer (the GSM8K final number, the MMLU letter) as its expected answer. GSM8K's license
and copyright notice:

```text
MIT License

Copyright (c) 2021 OpenAI

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

MMLU's license and copyright notice:

```text
MIT License

Copyright (c) 2020 Dan Hendrycks

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```
