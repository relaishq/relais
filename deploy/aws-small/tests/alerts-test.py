#!/usr/bin/env python3
"""When boot/alerts.py sends a message, and when it must not. No network, no AWS API.

TestSmallAWSTemplateStoreUsers runs the program against a real store and real
Relais programs, and rehearsal.sh with its real units.
"""
import contextlib
import importlib.util
import io
from pathlib import Path
import tempfile
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location('alerts', Path(__file__).resolve().parents[1] / 'boot/alerts.py')
alerts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(alerts)
OFF, IDLE, READY = ('none',) * 3, ('refused',) * 3, ('accepted', 'refused', 'accepted')
NOT_READY, UNUSED = 'media-host-not-ready', 'media-host-unused'


class Alerts(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.state = Path(directory.name) / 'state.json'
        self.now, self.published = 1e9, True
        self.environ = {
            'STATE_DIRECTORY': directory.name, 'RELAIS_MEDIA_HTTP': 'a:1 b:2 c:3', 'RELAIS_NOT_READY_SECONDS': '300',
            'RELAIS_UNUSED_SECONDS': '1800', 'RELAIS_REDIS_PREFIX': 'p:', 'RELAIS_REDIS_ADDR': 's:4',
            'RELAIS_REDIS_USERNAME': 'alerts', 'RELAIS_REDIS_PASSWORD': 'x'}

    def run_once(self, host, store, step=60):
        """Run after step seconds and return the subjects of the messages."""
        self.now += step
        sent = []

        def publish(_, subject, message):
            self.assertRegex(message, r'\nseconds=\d+ relay=\w+ workers=\d/2 calls=(\d+|unknown)\nhttps://')
            sent.append(subject.removeprefix('Relais: '))
            self.last = message
            return self.published

        read = mock.Mock(side_effect=OSError) if store is None else mock.Mock(return_value=store)
        with mock.patch.multiple(alerts, answer=mock.Mock(side_effect=host), read_store=read, publish=publish), \
                mock.patch.object(alerts.time, 'time', lambda: self.now), contextlib.redirect_stderr(io.StringIO()):
            alerts.run(self.environ)
        return sent

    def minutes(self, count, host, store):
        return [subject for _ in range(count) for subject in self.run_once(host, store)]

    def test_one_message_at_the_limit_and_one_at_the_end(self):
        self.assertEqual(self.minutes(5, OFF, (True, 0, 0)), [])
        self.assertEqual(self.minutes(30, OFF, (True, 0, 0)), [NOT_READY + ' started'])
        self.assertEqual(self.minutes(3, READY, (True, 1, 1)), [NOT_READY + ' ended'])
        self.assertEqual(self.minutes(30, IDLE, (False, 0, 2)), [])
        self.assertEqual(self.minutes(30, IDLE, (False, 0, 2)), [UNUSED + ' started'])
        self.assertEqual(self.minutes(30, OFF, (False, 0, 2)), [UNUSED + ' ended'])

    def test_normal_life_is_silent(self):
        for changes in range(0, 40, 2):
            self.assertEqual(self.minutes(3, OFF, (True, 0, changes)), [])
            self.assertEqual(self.minutes(60, READY, (True, 1, changes + 1)), [])
            self.assertEqual(self.minutes(15, IDLE, (False, 0, changes + 2)), [])
            self.assertEqual(self.minutes(60, OFF, (False, 0, changes + 2)), [])

    def test_a_worker_must_serve_too(self):
        self.assertEqual(self.minutes(7, ('accepted', 'refused', 'refused'), (True, 0, 0)), [NOT_READY + ' started'])

    def test_a_call_between_two_runs_counts(self):
        for changes in range(0, 40, 2):
            self.assertEqual(self.minutes(20, READY, (True, 0, changes)), [])

    def test_unreadable_store(self):
        # It cannot show that a call waits, or that a call does not wait any more.
        self.assertEqual(self.minutes(10, OFF, None), [])
        self.assertEqual(self.minutes(7, OFF, (True, 0, 0)), [NOT_READY + ' started'])
        self.assertEqual(self.minutes(10, OFF, None), [])
        self.assertEqual(self.minutes(1, READY, (True, 1, 1)), [NOT_READY + ' ended'])
        # A long call can run now. Its owner must not be told that nobody calls.
        self.assertEqual(self.minutes(60, READY, None), [])
        # A host that serves is ready, also without a store.
        self.assertEqual(self.minutes(7, OFF, (True, 0, 1)), [NOT_READY + ' started'])
        self.assertEqual(self.minutes(1, READY, None), [NOT_READY + ' ended'])

    def test_time_that_nobody_watched(self):
        self.run_once(OFF, (True, 0, 0))
        self.assertEqual(self.run_once(OFF, (True, 0, 0), 86400), [])
        self.assertEqual(self.run_once(OFF, (True, 0, 0), -86400), [])
        self.assertEqual(self.minutes(4, OFF, (True, 0, 0)), [])
        self.assertEqual(self.run_once(OFF, (True, 0, 0)), [NOT_READY + ' started'])
        # The end is reported after such a time too.
        self.assertEqual(self.run_once(READY, (True, 1, 1), 86400), [NOT_READY + ' ended'])

    def test_a_lost_message_is_sent_again(self):
        started, ended = NOT_READY + ' started', NOT_READY + ' ended'
        self.published = False
        self.assertEqual(self.minutes(7, OFF, (True, 0, 0)), [started] * 2)
        # The state ends, comes back and lasts, while no message gets out.
        self.assertEqual(self.minutes(2, READY, (True, 1, 1)), [started] * 2)
        self.assertEqual(self.minutes(7, OFF, (True, 0, 2)), [started] * 7)
        self.published = True
        self.assertEqual(self.minutes(1, OFF, (True, 0, 2)), [started, ended, started])
        self.assertEqual(self.minutes(5, OFF, (True, 0, 2)), [])

    def test_unknown_time_does_not_count(self):
        self.minutes(6, OFF, (True, 0, 0))
        self.minutes(10, OFF, None)
        self.run_once(READY, (True, 1, 1))
        self.assertIn('\nseconds=300 ', self.last)

    def test_messages_do_not_pile_up(self):
        self.published = False
        for _ in range(20):
            self.minutes(6, OFF, (True, 0, 0))
            self.minutes(1, READY, (True, 0, 0))
        self.published = True
        self.assertEqual(len(self.run_once(READY, (True, 0, 0))), 10)

    def test_a_request_without_an_answer(self):
        with mock.patch.object(alerts.subprocess, 'run', side_effect=alerts.subprocess.TimeoutExpired('aws', 20)), \
                contextlib.redirect_stderr(io.StringIO()):
            self.assertFalse(alerts.publish({'RELAIS_ALERT_TOPIC': 't', 'AWS_REGION': 'r'}, 's', 'm'))

    def test_no_message_without_a_saved_state(self):
        self.minutes(5, OFF, (True, 0, 0))
        self.state.with_suffix('.tmp').mkdir()
        with self.assertRaises(OSError):
            self.run_once(OFF, (True, 0, 0))

    def test_empty_state_file(self):
        self.state.write_text('')
        self.assertEqual(self.minutes(7, OFF, (True, 0, 0)), [NOT_READY + ' started'])

    def read_store(self, answers):
        connection = mock.MagicMock()
        connection.__enter__.return_value = connection
        connection.makefile.return_value = io.BytesIO(answers.replace(' ', '\r\n').encode())
        with mock.patch.object(alerts, 'connect', return_value=connection):
            return alerts.read_store(self.environ)

    def test_store_answers(self):
        self.assertEqual(self.read_store('+OK *2 $1 g $1 0 *2 $1 2 $2 17 '), (True, 2, 17))
        self.assertEqual(self.read_store('+OK *2 $1 g $1 1 *2 $1 0 $2 17 '), (False, 0, 17))
        self.assertEqual(self.read_store('+OK *2 $-1 $-1 *2 $-1 $-1 '), (False, 0, 0))
        for answers in ('', '-WRONGPASS ', '+OK -NOPERM ', '+OK *2 $1 g ', '+OK *2 $1 g $1 0 -NOPERM ', '+OK *2 $1 g $1 0 *2 $1 2 $2 ',
                        '+OK *2 $1 g $1 0 *2 $1 2 $2 1', '+OK *2 $2 g $1 0 *2 $1 2 $2 17 '):
            with self.subTest(answers), self.assertRaises(ValueError):
                self.read_store(answers)


if __name__ == '__main__':
    unittest.main()
