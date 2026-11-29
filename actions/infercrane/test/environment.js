"use strict";

// What the runner of a GitHub Actions job sets for a step. A test of the
// action that inherited any of it would depend on the job running the test:
// its run id and attempt, its event, its outputs and summary files, its
// inputs. On the second attempt of a workflow run, for one, an inherited
// GITHUB_RUN_ATTEMPT is already "2".
const RUNNER = /^(?:GITHUB_|RUNNER_|ACTIONS_|INPUT_)|^CI$/;

// The run every test of the action is part of, unless the test says otherwise.
const RUN = { GITHUB_RUN_ID: "4001", GITHUB_RUN_ATTEMPT: "1" };

// actionEnvironment is the environment a test starts the action in: this
// process's own, less everything a runner sets, plus the fixed run and what
// the test passes. Every test starts the action through it.
function actionEnvironment(extra = {}, inherited = process.env) {
  const env = {};
  for (const [key, value] of Object.entries(inherited)) if (!RUNNER.test(key)) env[key] = value;
  return { ...env, ...RUN, ...extra };
}

module.exports = { actionEnvironment };
