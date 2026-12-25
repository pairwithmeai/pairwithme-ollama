# Pair With Me Roadmap

## Direction

The free, open-source version of Pair With Me is for developers who want to use free or open models in their GitHub projects. It lets GitHub trigger Ollama runs with the model you choose, without sacrificing security or ease of use.

## 1. Publish an installation and usage wiki

Documentation is the immediate priority. A developer new to Pair With Me should be able to go from a fresh installation to a successful run in a GitHub project using the wiki alone.

**Milestone:** Publish a wiki that covers prerequisites and basic installation, getting started with a GitHub repository and a chosen Ollama model, and a first-use walkthrough that shows how to trigger a run and verify the result.

## 2. Add repository skills support

After the documentation milestone, add support for defining skills in a repository’s `.pairwithmeai/skills` directory and invoking them during Pair With Me runs.

**Milestone:** A developer can add a skill under `.pairwithmeai/skills` and use it in a run triggered from GitHub.
