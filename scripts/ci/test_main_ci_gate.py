"""The build job's red-main gate: a PR fails while main's latest completed push CI run failed."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

from test_docs_only import classify_step

# A stand-in for gh: it records its arguments, serves JSON from the environment
# and applies the caller's --jq filter with jq, as gh does with gojq.
FAKE_GH = r'''#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$FAKE_GH_LOG"
filter=
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
  if [ "${args[i]}" = --jq ]; then filter="${args[i + 1]}"; fi
done
case "$1 $2" in
  'run list') [ -z "${FAKE_RUN_FAIL:-}" ] || exit 1; json="$FAKE_RUNS" ;;
  'pr view') [ -z "${FAKE_PR_FAIL:-}" ] || exit 1; json="$FAKE_PR" ;;
  *) exit 2 ;;
esac
jq -r "$filter" <<< "$json"
'''


def runs(conclusion):
    return json.dumps([{'conclusion': conclusion, 'url': 'https://example.invalid/run/1'}])


def labels(*names):
    return json.dumps({'labels': [{'name': name} for name in names]})


@unittest.skipUnless(shutil.which('jq'), 'jq is required to apply the gh --jq filters')
class MainCIGate(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        bin_dir = Path(self.dir.name) / 'bin'
        bin_dir.mkdir()
        gh = bin_dir / 'gh'
        gh.write_text(FAKE_GH)
        gh.chmod(0o755)
        self.log = Path(self.dir.name) / 'gh.log'
        self.path = f'{bin_dir}{os.pathsep}{os.environ["PATH"]}'

    def gate(self, **fake):
        env = dict(os.environ, PATH=self.path, FAKE_GH_LOG=str(self.log), PR_NUMBER='42',
                   FAKE_RUNS=runs('success'), FAKE_PR=labels())
        env.update(fake)
        return subprocess.run(['bash', '-e', '-o', 'pipefail', '-c', classify_step('main-ci')], env=env,
                              capture_output=True, text=True)

    def test_green_or_unfinished_main_passes_without_reading_labels(self):
        for conclusion in ('success', 'cancelled', 'skipped'):
            with self.subTest(conclusion=conclusion):
                self.log.write_text('')
                result = self.gate(FAKE_RUNS=runs(conclusion), FAKE_PR_FAIL='1')
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertNotIn('pr view', self.log.read_text())

    def test_queries_latest_completed_main_push_run(self):
        self.gate()
        query = self.log.read_text().splitlines()[0]
        for arg in ('run list', '--workflow ci.yml', '--branch main', '--event push', '--status completed',
                    '--limit 1'):
            self.assertIn(arg, query)

    def test_red_main_fails(self):
        result = self.gate(FAKE_RUNS=runs('failure'), FAKE_PR=labels('bug', 'main-fixes'))
        self.assertEqual(result.returncode, 1)
        self.assertIn('Main CI is red (https://example.invalid/run/1)', result.stdout)
        self.assertIn('pr view 42', self.log.read_text())

    def test_red_main_with_main_fix_label_passes(self):
        result = self.gate(FAKE_RUNS=runs('failure'), FAKE_PR=labels('bug', 'main-fix'))
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('main-fix label', result.stdout)

    def test_lookup_errors_fail_closed(self):
        for fake, message in (({'FAKE_RUN_FAIL': '1'}, 'Cannot read main CI state'),
                              ({'FAKE_RUNS': '[]'}, 'No completed push CI run on main'),
                              ({'FAKE_RUNS': runs('failure'), 'FAKE_PR_FAIL': '1'}, 'labels cannot be read')):
            with self.subTest(message=message):
                result = self.gate(**fake)
                self.assertEqual(result.returncode, 1)
                self.assertIn(message, result.stdout)


if __name__ == '__main__':
    unittest.main()
