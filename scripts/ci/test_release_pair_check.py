"""The release check's pair selection: nominated peers, else the newest older release."""
import importlib.util
from pathlib import Path
import unittest

_spec = importlib.util.spec_from_file_location('release_pair_check', Path(__file__).resolve().parents[1] / 'release' / 'release_pair_check.py')
check = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(check)


class ReleasePairCheck(unittest.TestCase):
    def test_nominated_peers_exclude_self(self):
        self.assertEqual(check.nominated_peers({'tested_peers': ['0.5.0', 'self']}), ['0.5.0'])
        self.assertEqual(check.nominated_peers({'tested_peers': ['self']}), [])

    def test_newest_older_skips_prereleases_fixtures_and_newer_lines(self):
        tags = ['v0.4.5', 'v0.5.0', 'v0.10.0', 'fixture-partner-agent-665', 'v0.5.1-rc.1', 'v0.3.5']
        self.assertEqual(check.newest_older('0.5.1', tags), '0.5.0')
        self.assertEqual(check.newest_older('v0.11.0', tags), '0.10.0', 'numeric, not string, order')
        # A maintenance release on an older line pairs with that line.
        self.assertEqual(check.newest_older('0.4.6', tags), '0.4.5')

    def test_a_prerelease_candidate_is_older_than_its_release(self):
        self.assertEqual(check.newest_older('0.5.1-rc.1', ['v0.5.0', 'v0.5.1']), '0.5.0')
        self.assertIsNone(check.newest_older('0.5.0', ['v0.5.0', 'v0.6.0']))

    def test_refusal_target_fails_closed(self):
        self.assertEqual(check.refusal_target('0.5.1', ['v0.5.0', 'v0.6.0']), '0.5.0')
        self.assertIsNone(check.refusal_target('0.1.0', []), 'the first release has nothing to pair')
        self.assertIsNone(check.refusal_target('0.1.0', ['fixture-partner-agent-665']))
        with self.assertRaises(SystemExit):
            check.refusal_target('0.3.0', ['v0.4.0', 'v0.5.0'])


if __name__ == '__main__':
    unittest.main()
