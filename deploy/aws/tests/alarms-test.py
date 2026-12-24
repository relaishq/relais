#!/usr/bin/env python3
"""Default alarms: what fires each one, what must not, and every parameter choice.

Offline. The real probe code makes the samples over a simulated clock, the
resolved template supplies the alarms, and evaluate() applies CloudWatch's
documented missing-data rules:
https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/alarms-and-missing-data.html
"""
import copy
import importlib.util
import json
import re
import unittest

from template import ROOT, load, resolve

spec = importlib.util.spec_from_file_location('alerts', ROOT / 'boot/alerts.py')
alerts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(alerts)

OK, ALARM, UNKNOWN = 'OK', 'ALARM', 'INSUFFICIENT_DATA'
STACK = 'relais-offline'  # the name resolve() uses
EMAIL, TOPIC = 'ops@example.org', 'arn:aws:sns:us-east-1:' + '0' * 12 + ':ops'
CUSTOM_WORKER = {'WorkerArtifactURL': 'https://artifacts.example.org/worker', 'WorkerArtifactSHA256': 'a' * 64}
ALARMS = {'ControlUnavailableAlarm', 'NoReadyWorkerAlarm', 'RelayRedundancyMissingAlarm',
          'StoreRequirementAlarm', 'CallSetupFailuresAlarm', 'CapacityRefusalsAlarm', 'AlertSignalMissingAlarm'}
# AWS gives one example of how far back it looks past missing points: 5 for 3
# evaluation periods. It publishes no rule for other lengths.
EXTRA_RANGE = 2


def evaluate(points, periods, bad, missing, state):
    """The next state of an alarm whose every evaluated point must breach (M = N)."""
    real = [p for p in points[-(periods + EXTRA_RANGE):] if p is not None]
    if len(real) >= periods:
        return ALARM if all(map(bad, real[-periods:])) else OK
    if not all(map(bad, real)):
        return OK  # a real good point is always evaluated
    if missing == 'missing':
        return ALARM if real else UNKNOWN
    return {'breaching': ALARM, 'notBreaching': OK, 'ignore': state}[missing]


class Deployment:
    """One control host, minute by minute, as its probe sees and publishes it."""

    def __init__(self):
        self.now, self.start, self.totals, self.history = 1.8e9 + 30, 1.8e9 - 7200, [0, 0], None
        self.refused, self.placed, self.refusals = 0, 0, None

    def minute(self, state='serving', workers=2, store=1, stale=0, failed=0, scrape=True,
               host=True, delivered=True, restart=False, replaced=False, old_release=False, refused=0, placed=1):
        """Return the data CloudWatch receives in this minute."""
        self.now += 60
        if restart or replaced:
            self.start, self.totals = self.now - 20, [0, 0]
            self.refused = self.placed = 0
        if replaced:
            self.history = self.refusals = None
        self.totals = [self.totals[0] + failed, self.totals[1] + placed]
        self.refused, self.placed = self.refused + refused, self.placed + placed
        if not host:
            return []
        metrics = None
        if state is not None and scrape:
            metrics = {alerts.POOL_STALE: stale, alerts.READY_WORKERS: workers,
                       alerts.REFUSED: self.refused, alerts.PLACED: self.placed}
            if not old_release:
                metrics |= {alerts.STORE_LEASE: store, alerts.START: self.start,
                            **dict(zip(alerts.COUNTERS.values(), self.totals))}
        current = alerts.scrape_counters(metrics)
        if current is not None:
            self.history = alerts.observe(self.history, current, self.now)
        values = {**alerts.sample(state, metrics, True), **alerts.setup_gauges(self.history, current is not None, self.now)}
        refusals = alerts.observe_refusals(self.refusals, metrics, self.now)
        if refusals is not None:
            values |= alerts.refusal_gauge(self.refusals, refusals)
            self.refusals = refusals
        return alerts.metric_data(STACK, values) if delivered else []


HEALTHY = {}
CONTROL_DOWN = {'state': None}
NO_WORKER = {'state': 'control_unavailable', 'workers': 0}
ONE_RELAY = {'state': 'relay_redundancy_missing'}
# Without the store control is not ready and its pool observation goes stale.
STORE_DOWN = {'state': 'control_unavailable', 'store': 0, 'stale': 1}
HOST_GONE = {'host': False}
SETUP_FAILED = {'failed': 1}
FULL = {'refused': 3, 'placed': 0}  # every worker is ready and at its cap
FULL_UNSEEN = {'placed': 0}  # the same, while nobody calls
CHURN = {'refused': 3}  # a call ends, another takes its place, the rest are refused

# Every setting that decides when an alarm fires: metric, statistic, comparison,
# threshold, period, evaluated periods, breaching periods, missing data, warm-up.
BELOW, AT_LEAST = 'LessThanThreshold', 'GreaterThanOrEqualToThreshold'
SETTINGS = {
    'ControlUnavailableAlarm': ('ControlServing', 'Maximum', BELOW, 1, 60, 6, 6, 'ignore', None),
    'NoReadyWorkerAlarm': ('PlaceableWorkers', 'Maximum', BELOW, 1, 60, 6, 6, 'ignore', None),
    'RelayRedundancyMissingAlarm': ('RelayRedundancy', 'Maximum', BELOW, 1, 60, 15, 15, 'ignore', None),
    'StoreRequirementAlarm': ('StoreLeaseHealthy', 'Maximum', BELOW, 1, 60, 6, 6, 'ignore', None),
    'CallSetupFailuresAlarm': ('CallSetupFailures15m', 'Maximum', AT_LEAST, 5, 60, 1, 1, 'ignore', None),
    'CapacityRefusalsAlarm': ('CapacityRefusalMinutes', 'Maximum', AT_LEAST, 15, 60, 1, 1, 'ignore', None),
    'AlertSignalMissingAlarm': ('ProbeHeartbeat', 'Sum', BELOW, 1, 60, 6, 6, 'breaching', 15),
}
KNOWN_PROPERTIES = {'AlarmDescription', 'Namespace', 'MetricName', 'Dimensions', 'Statistic', 'ComparisonOperator',
                    'Threshold', 'Period', 'EvaluationPeriods', 'DatapointsToAlarm', 'TreatMissingData',
                    'WarmUpConfiguration', 'ActionsEnabled', 'AlarmActions', 'OKActions'}


def check_settings(found):
    for name, p in found.items():
        effective = (p['MetricName'], p['Statistic'], p['ComparisonOperator'], p['Threshold'], p['Period'],
                     p['EvaluationPeriods'], p.get('DatapointsToAlarm', p['EvaluationPeriods']), p['TreatMissingData'],
                     p.get('WarmUpConfiguration', {}).get('WarmUpPeriodDurationInMinutes'))
        assert effective == SETTINGS[name], (name, effective)
        assert p.get('ActionsEnabled', True) is True, name + ' would notify nobody'
        assert p['Namespace'] == alerts.NAMESPACE, name
        assert set(p) <= KNOWN_PROPERTIES, (name, 'has a setting that run() does not model')


def alarms(template=None, **parameters):
    resources = resolve(template or load(), **parameters)
    return {n: r['Properties'] for n, r in resources.items() if r['Type'] == 'AWS::CloudWatch::Alarm'}


def play(minutes):
    deployment = Deployment()
    return [deployment.minute(**minute) for minute in minutes]


def run(properties, series, state=UNKNOWN):
    """Evaluate one alarm, created at the first minute, after every minute; return its states."""
    statistic = {'Sum': sum, 'Maximum': max, 'Minimum': min}[properties['Statistic']]
    threshold = properties['Threshold']
    bad = {BELOW: lambda v: v < threshold, AT_LEAST: lambda v: v >= threshold}[properties['ComparisonOperator']]
    values = [[e['Value'] for e in minute if properties['Namespace'] == alerts.NAMESPACE
               and e['MetricName'] == properties['MetricName'] and e['Dimensions'] == properties['Dimensions']]
              for minute in series]
    assert properties['Period'] == 60, 'the probe publishes gauges once a minute'
    points = [statistic(v) if v else None for v in values]
    periods, states = properties['EvaluationPeriods'], []
    warm_up = properties.get('WarmUpConfiguration', {}).get('WarmUpPeriodDurationInMinutes', 0)
    for now in range(1, len(points) + 1):
        # A warm-up ends early when data fills the evaluation window.
        if now <= warm_up and (now < periods or None in points[now - periods:now]):
            states.append(UNKNOWN)
            continue
        warm_up = 0
        state = evaluate(points[:now], periods, bad, properties['TreatMissingData'], state)
        states.append(state)
    return states


def changes(states):
    """Every state the alarm passes through, from its creation."""
    states = [UNKNOWN, *states]
    return [s for i, s in enumerate(states) if i == 0 or s != states[i - 1]]


def fired(minutes, deployed=None, before=30):
    """Return alarm -> the fault minute after which it fires."""
    result = {}
    series = play([HEALTHY] * before + minutes)
    for name, properties in (deployed or alarms()).items():
        states = run(properties, series)
        assert ALARM not in states[:before], name
        if ALARM in states:
            result[name] = states.index(ALARM) + 1 - before
    return result


class AlarmTest(unittest.TestCase):
    def test_evaluation_matches_the_aws_table(self):
        rows = {'0-X-X': (OK, OK, OK, OK), '0----': (OK, OK, OK, OK), '-----': (UNKNOWN, 'kept', ALARM, OK),
                '0XX-X': (ALARM,) * 4, '--X--': (ALARM, 'kept', ALARM, OK)}
        for text, expected in rows.items():
            points = [{'0': 0, 'X': 1, '-': None}[c] for c in text]
            actual = tuple(evaluate(points, 3, bool, m, 'kept') for m in ('missing', 'ignore', 'breaching', 'notBreaching'))
            self.assertEqual(actual, expected, text)

    def test_healthy_deployment_is_ok_everywhere(self):
        for name, properties in alarms().items():
            self.assertEqual(changes(run(properties, play([HEALTHY] * 60))), [UNKNOWN, OK], name)

    def test_each_failure_class_fires_its_alarm(self):
        cases = {
            'control unavailable': (CONTROL_DOWN, {'ControlUnavailableAlarm': 6}),
            'no placeable worker': (NO_WORKER, {'NoReadyWorkerAlarm': 6, 'ControlUnavailableAlarm': 6}),
            'relay redundancy missing': (ONE_RELAY, {'RelayRedundancyMissingAlarm': 15}),
            'store requirement not met': (STORE_DOWN, {'StoreRequirementAlarm': 6, 'ControlUnavailableAlarm': 6}),
            'repeated call setup failures': (SETUP_FAILED, {'CallSetupFailuresAlarm': 5}),
            'every worker full': (FULL, {'CapacityRefusalsAlarm': 16}),
            'control host or probe gone': (HOST_GONE, {'AlertSignalMissingAlarm': 6 + EXTRA_RANGE}),
        }
        self.assertEqual({n for _, names in cases.values() for n in names}, ALARMS)
        for name, (fault, expected) in cases.items():
            with self.subTest(name):
                self.assertEqual(fired([fault] * 40), expected)

    def test_a_fault_one_minute_too_short_does_not_fire(self):
        for fault, minutes in ((CONTROL_DOWN, 5), (NO_WORKER, 5), (STORE_DOWN, 5), (ONE_RELAY, 14),
                               (HOST_GONE, 5), (SETUP_FAILED, 4), (FULL, 15)):
            self.assertEqual(fired([fault] * minutes + [HEALTHY] * 30), {})

    def test_normal_operations_do_not_fire(self):
        cases = {
            # 180 s is the longest boot waits for control, or for a worker's test call.
            'planned control restart': [CONTROL_DOWN] * 3 + [{'restart': True}],
            'one of two workers replaced, slowly': [{'workers': 1}] * 60,
            'one relay process or host restarts': [ONE_RELAY] * 7,
            'store failover': [STORE_DOWN] * 3,
            'control host restarts': [HOST_GONE] * 3 + [CONTROL_DOWN] * 2 + [{'restart': True}],
            'the probe misses single minutes': [HOST_GONE, HEALTHY] * 20,
            # Two workers with the default cap of two calls, each lost once in 15 minutes.
            'a failure every five minutes': ([SETUP_FAILED] + [HEALTHY] * 4) * 16,
            'a burst that finds room': [FULL] * 3,
            'a burst every ten minutes, with room between': ([FULL] * 2 + [HEALTHY] * 8) * 6,
            'full workers while nobody is refused': [FULL_UNSEEN] * 60,
            # The worker unit stops within 15 s; readiness of the restarted one may take 180 s.
            'planned drain with the other worker full': [{**FULL, 'workers': 1}] * 4,
            # Boot waits up to 180 s for readiness and 180 s for a test call.
            'one worker replaced with the other full': [{**FULL, 'workers': 1}] * 6,
            'the same with twice the time': [{**FULL, 'workers': 1}] * 12,
            'setups in flight on two replaced workers': [{'failed': 2}] + [HEALTHY] * 5 + [{'failed': 2}],
        }
        for name, minutes in cases.items():
            with self.subTest(name):
                self.assertEqual(fired(minutes + [HEALTHY] * 30), {})

    def test_spread_out_failures_fire(self):
        for spacing in (1, 2, 3, 4):
            minutes = ([SETUP_FAILED] + [HEALTHY] * spacing) * 5
            last = 4 * (spacing + 1) + 1  # minute of the fifth failure
            self.assertEqual(fired(minutes), {'CallSetupFailuresAlarm': last} if last <= 17 else {}, spacing)
        # The widest spread that is still inside 15 minutes.
        minutes = [HEALTHY] * 15
        for i in (0, 3, 7, 11, 14):
            minutes[i] = SETUP_FAILED
        self.assertEqual(fired(minutes), {'CallSetupFailuresAlarm': 15})
        # One lost publication delays the alarm but does not hide it.
        minutes = [{'failed': 4}] + [HEALTHY] * 13 + [{'failed': 1, 'delivered': False}] + [HEALTHY] * 10
        self.assertEqual(fired(minutes), {'CallSetupFailuresAlarm': 16})

    def test_a_full_pool_fires_with_churn_or_few_callers(self):
        self.assertEqual(fired([CHURN] * 40), {'CapacityRefusalsAlarm': 16})
        # Refusals up to 5 minutes apart are one period, even while calls get in.
        self.assertEqual(fired(([CHURN] + [HEALTHY] * 3) * 10), {'CapacityRefusalsAlarm': 17})
        # When nobody gets in, one refused caller every 8 minutes is enough.
        self.assertEqual(fired(([FULL] + [FULL_UNSEEN] * 7) * 5), {'CapacityRefusalsAlarm': 17})

    def test_a_full_pool_fires_once_and_clears_once(self):
        properties = alarms()['CapacityRefusalsAlarm']
        interruptions = {'none': {}, 'publish refused': {'delivered': False}, 'control unreadable': {'scrape': False},
                         'control restarted': {'restart': True}, 'host gone': HOST_GONE}
        for name, minute in interruptions.items():
            for start in range(0, 50, 7):
                minutes = [HEALTHY] * 10 + [FULL] * 30 + [HEALTHY] * 30
                minutes[start + 10:start + 14] = [{**m, **minute} for m in minutes[start + 10:start + 14]]
                with self.subTest(name, start=start):
                    self.assertEqual(changes(run(properties, play(minutes))), [UNKNOWN, OK, ALARM, OK])
        # Silence neither clears nor raises it.
        self.assertEqual(changes(run(properties, play([HEALTHY] * 10 + [FULL] * 20 + [HOST_GONE] * 60))), [UNKNOWN, OK, ALARM])
        self.assertEqual(changes(run(properties, play([HEALTHY] * 10 + [FULL] * 10 + [HOST_GONE] * 60))), [UNKNOWN, OK])

    def test_a_missed_minute_does_not_reset_a_fault(self):
        self.assertEqual(fired([CONTROL_DOWN] * 3 + [HOST_GONE] + [CONTROL_DOWN] * 3 + [HEALTHY] * 20), {'ControlUnavailableAlarm': 7})

    def test_one_burst_never_fires_twice(self):
        properties, burst = alarms()['CallSetupFailuresAlarm'], [{'failed': 3}, {'failed': 2}]
        interruptions = {'host gone': HOST_GONE, 'publish refused': {'delivered': False},
                         'control unreadable': {'scrape': False}, 'control down': CONTROL_DOWN}
        for name, minute in interruptions.items():
            for start in range(18):  # 0 and 1 stop inside the burst
                for length in (1, 3, 5, 12, 16, 40):
                    minutes = burst + [HEALTHY] * 90
                    minutes[start:start + length] = [{**m, **minute} for m in minutes[start:start + length]]
                    for back in (HEALTHY, {'restart': True}, {'replaced': True}):
                        after = [*minutes[:start + length], back, *minutes[start + length:]]
                        with self.subTest(name, start=start, length=length, back=back):
                            seen = changes(run(properties, play([HEALTHY] * 30 + after)))
                            self.assertIn(seen, ([UNKNOWN, OK, ALARM, OK], [UNKNOWN, OK]))
                            # Only a lost observation can hide the burst: the host or control
                            # vanished with its counters, or stayed unseen past the window.
                            if seen == [UNKNOWN, OK]:
                                self.assertLess(start, 2)
                                self.assertTrue(length >= 16 or back != HEALTHY, 'a short gap lost the burst')

    def test_silence_after_a_burst_changes_nothing(self):
        properties = alarms()['CallSetupFailuresAlarm']
        for healthy in range(14):
            states = run(properties, play([HEALTHY] * 30 + [{'failed': 3}, {'failed': 2}] + [HEALTHY] * healthy + [HOST_GONE] * 60))
            self.assertEqual(changes(states), [UNKNOWN, OK, ALARM], healthy)
        states = run(properties, play([HEALTHY] * 30 + [{'failed': 3}] + [HOST_GONE] * 60))
        self.assertEqual(changes(states), [UNKNOWN, OK], 'three failures, then silence')

    def test_refused_publications_lose_no_failure(self):
        hidden = [{'failed': 5, 'delivered': False}] + [{'delivered': False}] * 3
        self.assertEqual(fired(hidden + [HEALTHY] * 30), {'CallSetupFailuresAlarm': 5})

    def test_an_incomplete_count_is_visible_and_never_ok(self):
        series = play([HEALTHY] * 30 + [{'failed': 2, 'restart': True}] + [HEALTHY] * 30)
        named = [{e['MetricName']: e['Value'] for e in minute} for minute in series]
        incomplete = [m for m in named[30:] if m['CallSetupCountKnown'] == 0]
        self.assertEqual(len(incomplete), 15)
        for minute in incomplete:
            self.assertNotIn('CallSetupFailures15m', minute)
        self.assertEqual(named[-1]['CallSetupFailures15m'], 0)

    def test_unknown_never_clears_or_raises_a_state_alarm(self):
        for name, fault in (('ControlUnavailableAlarm', CONTROL_DOWN), ('RelayRedundancyMissingAlarm', ONE_RELAY),
                            ('CallSetupFailuresAlarm', {'failed': 5})):
            states = run(alarms()[name], play([HEALTHY] * 20 + [fault] * 20 + [HOST_GONE] * 60))
            self.assertEqual(changes(states), [UNKNOWN, OK, ALARM], name + ' was cleared by silence')
        # Release 0.5.0 publishes neither signal: those alarms never claim OK.
        series = play([{'old_release': True}] * 60)
        states = {name: changes(run(properties, series)) for name, properties in alarms().items()}
        silent = {'StoreRequirementAlarm', 'CallSetupFailuresAlarm'}
        self.assertEqual(states, {n: [UNKNOWN] if n in silent else [UNKNOWN, OK] for n in ALARMS})

    def test_alarms_clear_once_after_recovery(self):
        for name, fault in (('ControlUnavailableAlarm', CONTROL_DOWN), ('AlertSignalMissingAlarm', HOST_GONE),
                            ('CallSetupFailuresAlarm', SETUP_FAILED)):
            states = run(alarms()[name], play([HEALTHY] * 20 + [fault] * 30 + [HEALTHY] * 40))
            self.assertEqual(changes(states), [UNKNOWN, OK, ALARM, OK], name)

    def test_warm_up_covers_a_slow_start_only(self):
        properties = alarms()['AlertSignalMissingAlarm']
        self.assertEqual(changes(run(properties, play([HOST_GONE] * 9 + [HEALTHY] * 30))), [UNKNOWN, OK])
        states = run(properties, play([HOST_GONE] * 30))
        self.assertEqual((changes(states), states.index(ALARM)), ([UNKNOWN, ALARM], 15), 'a probe that never starts is reported')
        # Data ends the warm-up: a host lost soon after creation is reported without waiting for it.
        states = run(properties, play([HEALTHY] * 6 + [HOST_GONE] * 30))
        self.assertEqual(states.index(ALARM), 6 + 6 + EXTRA_RANGE - 1)
        del properties['WarmUpConfiguration']
        self.assertEqual(run(properties, play([HOST_GONE] * 9 + [HEALTHY] * 30))[0], ALARM, 'why the warm-up exists')

    def test_settings_are_exact(self):
        check_settings(alarms())
        self.assertEqual(set(alarms()), set(SETTINGS))
        self.assertEqual(SETTINGS['CallSetupFailuresAlarm'][3], alerts.ALARM_FAILURES)
        for name, change in (('AlertSignalMissingAlarm', {'DatapointsToAlarm': 1}),
                             ('NoReadyWorkerAlarm', {'ActionsEnabled': False}),
                             ('CallSetupFailuresAlarm', {'Period': 300}),
                             ('CallSetupFailuresAlarm', {'Period': 900, 'Statistic': 'Sum'}),
                             ('AlertSignalMissingAlarm', {'WarmUpConfiguration': {}}),
                             ('ControlUnavailableAlarm', {'EvaluationInterval': 3600})):
            template = load()
            template['Resources'][name]['Properties'].update(change)
            with self.subTest(name, change=change), self.assertRaises(AssertionError):
                check_settings(alarms(template))

    def test_wrong_settings_would_miss_the_fault(self):
        for name, change in (('AlertSignalMissingAlarm', {'TreatMissingData': 'ignore'}),
                             ('AlertSignalMissingAlarm', {'TreatMissingData': 'notBreaching'}),
                             ('ControlUnavailableAlarm', {'MetricName': 'ControlReady'}),
                             ('ControlUnavailableAlarm', {'Dimensions': []}),
                             ('ControlUnavailableAlarm', {'Namespace': 'Other'})):
            template = load()
            template['Resources'][name]['Properties'].update(change)
            fault = HOST_GONE if name == 'AlertSignalMissingAlarm' else CONTROL_DOWN
            self.assertNotIn(name, fired([fault] * 40, alarms(template)), change)

    def test_alarms_follow_the_first_test_call(self):
        resources = load()['Resources']
        for name in ALARMS:
            depends = resources[name]['DependsOn']
            self.assertIn('WorkerPool', [depends] if isinstance(depends, str) else depends, name)

    def test_text_carries_no_identifiers(self):
        for name, properties in alarms(AlertEmail=EMAIL).items():
            text = properties['AlarmDescription']
            self.assertIsNone(re.search(r'\d+\.\d+\.\d+\.\d+|\d{12}|@|arn:', text), name)
            self.assertIn('/deploy/aws/README.md#default-alerts', text)
            self.assertEqual(properties['Dimensions'], [{'Name': 'Stack', 'Value': STACK}])
            self.assertNotIn('AlarmName', properties)


class ParameterTest(unittest.TestCase):
    def test_every_combination(self):
        template = load()
        defaults = {n: template['Parameters'][n]['Default'] for n in ('EnableDefaultAlarms', 'AlertEmail', 'AlertTopicArn')}
        self.assertEqual(defaults, {'EnableDefaultAlarms': 'true', 'AlertEmail': '', 'AlertTopicArn': ''})
        for profile in ('lean', 'resilience'):
            for worker in ({}, CUSTOM_WORKER):
                for enabled in ('true', 'false'):
                    for email, topic in (('', ''), (EMAIL, ''), ('', TOPIC), (EMAIL, TOPIC)):
                        with self.subTest(profile=profile, custom=bool(worker), enabled=enabled, email=email, topic=topic):
                            parameters = {'EnableDefaultAlarms': enabled, 'AlertEmail': email, 'AlertTopicArn': topic, **worker}
                            if email and topic:
                                with self.assertRaisesRegex(ValueError, 'not both'):
                                    resolve(template, profile, **parameters)
                                continue
                            self.check(resolve(template, profile, **parameters), enabled == 'true', email, topic, not worker)

    def check(self, resources, enabled, email, topic, relay_set):
        found = {n: r['Properties'] for n, r in resources.items() if r['Type'] == 'AWS::CloudWatch::Alarm'}
        self.assertEqual(set(found), (ALARMS if relay_set else ALARMS - {'RelayRedundancyMissingAlarm'}) if enabled else set())
        messages = {n: r['Properties'] for n, r in resources.items() if r['Type'].startswith('AWS::SNS::')}
        self.assertEqual(messages, {'AlertTopic': {}, 'AlertEmailSubscription': {
            'TopicArn': 'AlertTopic', 'Protocol': 'email', 'Endpoint': EMAIL}} if enabled and email else {})
        expected = ['AlertTopic'] if email else [TOPIC] if topic else None
        for name, properties in found.items():
            self.assertEqual((properties['AlarmActions'], properties['OKActions']), (expected, expected), name)

    def test_destination_patterns(self):
        parameters = load()['Parameters']
        for name, valid, invalid in (
                ('AlertEmail', ['', EMAIL, 'a.b+c@mail.example.org'], ['ops', 'ops@', 'ops@host', 'a b@example.org', EMAIL + ',x@example.org']),
                ('AlertTopicArn', ['', TOPIC, TOPIC.replace(':aws:', ':aws-us-gov:')],
                 ['ops', TOPIC + '.fifo', TOPIC + ':subscription', TOPIC.replace(':sns:', ':sqs:')])):
            pattern = parameters[name]['AllowedPattern']
            for value in valid:
                self.assertTrue(re.fullmatch(pattern, value), value)
            for value in invalid:
                self.assertFalse(re.fullmatch(pattern, value), value)

    def test_alarms_never_change_a_host(self):
        # Alarms reach a host only through its metadata, which it reads at first
        # boot. An equal Properties block means no replacement and no restart.
        template = load()
        for profile in ('lean', 'resilience'):
            control = 'SharedHost' if profile == 'lean' else 'ControlHost'
            on, off = (resolve(template, profile, EnableDefaultAlarms=v, AlertEmail=e) for v, e in (('true', EMAIL), ('false', '')))
            for name, resource in on.items():
                if resource['Type'] in ('AWS::EC2::Instance', 'AWS::EC2::LaunchTemplate', 'AWS::AutoScaling::AutoScalingGroup'):
                    self.assertEqual(resource['Properties'], off[name]['Properties'], name)
                    self.assertEqual(resource.get('Metadata') == off[name].get('Metadata'), name != control, name)
            for resources, flag in ((on, 'true'), (off, 'false')):
                files = resources[control]['Metadata']['RelaisFiles']
                self.assertEqual(json.loads(files['/etc/relais/node.json']['content'])['alerts'], flag)
                settings = dict(line.split('=', 1) for line in files['/etc/relais/node.env']['content'].splitlines())
                self.assertEqual(alerts.settings(settings), ('http://10.42.10.20:24710', STACK, 'us-east-1'))

    def test_both_destinations_need_the_rule(self):
        template = copy.deepcopy(load())
        del template['Rules']['OneAlertDestination']
        resolve(template, AlertEmail=EMAIL, AlertTopicArn=TOPIC)  # nothing else refuses it


if __name__ == '__main__':
    unittest.main(verbosity=2)
