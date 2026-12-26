# Pair With Me Roadmap

## Direction

The free, open-source version of Pair With Me is for developers who want to use free or open models in their GitHub projects. It lets GitHub trigger Ollama runs with the model you choose, without sacrificing security or ease of use.

## 1. Publish an installation and usage wiki — published

The [Pair With Me for Ollama wiki](https://github.com/pairwithmeai/pairwithme-ollama/wiki) is live. Its [installation guide](https://github.com/pairwithmeai/pairwithme-ollama/wiki/Installation) covers prerequisites, GitHub App and Ollama setup, deployment, and how to verify the first run from a GitHub comment.

## 2. Add repository skills support — experimental

`/implement` can load skills committed as `.pairwithmeai/skills/<skill_name>/SKILL.md` on the repository’s default branch. A developer can request a skill by name in a GitHub `/implement` comment. This support is experimental and opt-in through `/implement`; `/ask` and `/spec` do not load repository skills.

## 3. Add indexed checkout search as an `/ask` fallback — experimental

**Goal:** Let people ask what a codebase does without knowing its filenames or symbols. An empty issue/PR search or directory listing is not evidence that a feature is missing.

- Keep the existing lightweight lookups first. For a question about current code, when issue/PR `search` or `browse_repository`’s `find` or `list` returns no useful leads, have the worker invoke a `find_code` fallback.
- Reuse `/implement`’s repository archive preparation and sandbox checkout for the fallback, pinned to the same authorized default-branch commit as the rest of the `/ask` run. Supply the checkout only when the fallback is needed. Reuse source intake, not implementation permissions: the checkout is read-only, the sandbox remains offline, and `/ask` gets no shell, file edits, skill execution, or draft PR creation.
- Build a bounded, per-run text index in the sandbox over paths and tracked text files, including source, tests, and docs. Return matching excerpts with paths, line ranges, and the commit SHA. Cap checkout and index size, indexing time, and result count; report incomplete coverage explicitly. `/ask` should verify relevant matches before answering and say what it checked if evidence is still insufficient.

**Milestone:** With no useful results from the initial lookups, asking whether repository skills are supported finds and cites the implementation in `cmd/sandbox-agent/skills.go` and its call site in `cmd/sandbox-agent/run.go`. The answer distinguishes `/implement` support from `/ask` and does not mistake a missing `.pairwithmeai/skills` directory for missing product support.
