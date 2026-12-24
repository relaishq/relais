#!/usr/bin/env python3
"""Classify untrusted report JSON; emit only fixed signatures and fixed reasons.

The workflow checks out this script and its loader from the default branch.
Load that sibling by its trusted path so the CLI also works with Python -I.
"""
import importlib.util
import json
import math
import os
from pathlib import Path
import sys

SPEC = importlib.util.spec_from_file_location(
    'rehearsal_summary', Path(__file__).resolve().with_name('rehearsal_summary.py'))
SUMMARY = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(SUMMARY)

GATES = ('rollout', 'control-restart', 'upgrade-rollback', 'relay-deploy')
GENERATOR = {'generator-event-exclusion', 'generator-interval-ns-max'}
NOT_KNOWN = 'not-known'


def count(value):
    return type(value) is int and value >= 0


def clean_cpu(row, allow_exclusion=False):
    if not isinstance(row, dict):
        return False
    causes = row.get('causes')
    if not isinstance(causes, list) or not all(isinstance(c, str) for c in causes):
        return False
    if not ((row.get('passed') is True and causes == []) or
            (allow_exclusion and row.get('passed') is False and set(causes) == GENERATOR)):
        return False
    if any(type(row.get(k)) is not int or row[k] != 0
           for k in ('decoderDropped', 'decoderErrors', 'duplicatePackets')):
        return False
    checks = row.get('checks')
    return isinstance(checks, list) and all(
        isinstance(c, dict) and c.get('rule') == 'generator-interval-ns-max' and
        count(c.get('observed')) and count(c.get('limit')) and c['observed'] > c['limit']
        for c in checks)


def clean_media(media, expected_gates):
    if not isinstance(media, dict) or media.get('status') not in ('passed', 'inconclusive'):
        return False
    if any(type(media.get(k)) is not int or media[k] != 0
           for k in ('failedMetrics', 'decryptionFailures', 'iceRestarts')):
        return False
    diagnostics = media.get('phaseDiagnostics')
    if (not isinstance(diagnostics, list) or len(diagnostics) != len(expected_gates) or
            any(not isinstance(row, dict) for row in diagnostics) or
            [row.get('gate') for row in diagnostics] != list(expected_gates)):
        return False
    for row in diagnostics:
        if (row.get('included') is not True or row.get('cause') != '' or
              row.get('issue') != {'path': '', 'reason': ''}):
            return False
    return True


def before_gates(report):
    return (all(report.get(k) == [] for k in
                ('gates', 'clocks', 'callerTiming', 'timingUndecided', 'exemptions')) and
            'pooledMedia' in report and report['pooledMedia'] is None)


def classify_clock_select(report):
    if (report.get('verdict') != 'failed' or report.get('latched') is not False or
            report.get('cleanup') is not True or report.get('uncertainties') != [] or
            report.get('errors') != ['clock-binding-failed', 'clock-binding-missing']):
        return NOT_KNOWN, 'not-a-clock-selection-only-failure'
    expected = {'clock-binding-failed', 'clock-binding-missing', 'calibration-failed',
                'gate-count-differs', 'pooled-media-not-passed'}
    failures = report.get('failures')
    if (not isinstance(failures, list) or len(failures) != len(expected) or
            not all(isinstance(f, str) for f in failures) or set(failures) != expected):
        return NOT_KNOWN, 'unexplained-failure-code'
    if not before_gates(report):
        return NOT_KNOWN, 'work-present-before-clock-selection'
    clock = report['clockSelection']
    windows = clock.get('failedWindows')
    if (not isinstance(windows, list) or not windows or any(
            not isinstance(w, dict) or w.get('cause') != 'clock-select-ceiling' for w in windows)):
        return NOT_KNOWN, 'clock-selection-windows-not-ceiling'
    if reason := unstarted_cpu_error(report.get('cpu')):
        return NOT_KNOWN, reason
    return 'clock-select-flake', 'clock-select-ceiling-before-any-gate'


def unstarted_cpu_error(cpu):
    if (not isinstance(cpu, dict) or cpu.get('callerAffinities') != [] or
            cpu.get('phases') != []):
        return 'cpu-work-present-before-clock-selection'
    calibration = cpu.get('calibration')
    if (not isinstance(calibration, dict) or calibration.get('passed') is not False or
            calibration.get('checks') != [] or
            calibration.get('causes') != ['incomplete-calibration-evidence'] or any(
                type(calibration.get(k)) is not int or calibration[k] != 0 for k in
                ('samples', 'mediaNs', 'flaggedNs', 'flaggedPercent', 'peakP99Ns', 'peakMaxNs',
                 'peakCpuPerGomaxprocs', 'decoderDropped', 'decoderErrors', 'completedCalls',
                 'duplicatePackets'))):
        return 'calibration-not-unstarted'
    window = calibration.get('mediaWindow')
    if (not isinstance(window, dict) or window.get('flaggedIntervals') != [] or any(
            type(window.get(k)) is not int or window[k] != 0 for k in
            ('firstVideoSendOffsetMs', 'hangUpOffsetMs', 'clippedFlaggedMs', 'mediaWindowMs'))):
        return 'calibration-media-present-before-clock-selection'
    return None


def classify(report):
    if not isinstance(report, dict) or type(report.get('schemaVersion')) is not int or report['schemaVersion'] != 1:
        return NOT_KNOWN, 'unsupported-report'
    if report.get('errors') == ['boot-failed', 'registry-rate-limited']:
        expected = report['errors'] + ['calibration-failed', 'gate-count-differs',
                                       'pooled-media-not-passed', 'relay-host-loss-not-passed']
        if (report.get('verdict') == 'failed' and report.get('cleanup') is True and
                report.get('latched') is False and report.get('uncertainties') == [] and
                report.get('failures') == expected and
                all(k not in report for k in ('clockSelection', 'clockCoverage', 'relayLoss', 'headCaller', 'partR')) and
                before_gates(report) and unstarted_cpu_error(report.get('cpu')) is None):
            return 'registry-rate-limit-flake', 'base-image-pull-rate-limited'
        return NOT_KNOWN, 'not-a-registry-only-boot-failure'
    clock = report.get('clockSelection')
    if isinstance(clock, dict) and clock.get('cause') == 'clock-select-ceiling':
        return classify_clock_select(report)
    if (report.get('verdict') != 'failed' or report.get('latched') is not False or
            report.get('cleanup') is not True or report.get('errors') != [] or
            report.get('uncertainties') != []):
        return NOT_KNOWN, 'not-a-clean-failure'
    failures = report.get('failures')
    if not isinstance(failures, list) or not failures or not all(isinstance(f, str) for f in failures):
        return NOT_KNOWN, 'missing-failures'
    gates = report.get('gates')
    if (not isinstance(gates, list) or len(gates) != len(GATES) or
            any(not isinstance(g, dict) for g in gates) or
            [g.get('gate') for g in gates] != list(GATES)):
        return NOT_KNOWN, 'gate-count-or-order-differs'
    cpu = report.get('cpu')
    if not isinstance(cpu, dict) or not clean_cpu(cpu.get('calibration')):
        return NOT_KNOWN, 'calibration-not-clean'
    # Preparation refusal never creates a gate media phase. Later gates must
    # still complete; prior-gate-stopped is not explained by this signature.
    refused = [g for g in gates if g.get('reason') == 'clock-lease-expired' and
               g.get('category', '') == '' and g.get('procedureCompleted') is False]
    gate_name = refused[0]['gate'] if len(refused) == 1 else None
    population = tuple(g for g in GATES if g != gate_name)
    phases = cpu.get('phases')
    if (not isinstance(phases, list) or len(phases) != len(population) or
            not all(clean_cpu(p, gate_name is None) for p in phases)):
        return NOT_KNOWN, 'generator-evidence-not-clean'
    clock = report.get('clockSelection')
    coverage = report.get('clockCoverage')
    if (not isinstance(clock, dict) or clock.get('cause') != '' or
            not isinstance(coverage, dict) or coverage.get('falsified') is not False or
            coverage.get('drainComplete') is not True):
        return NOT_KNOWN, 'clock-evidence-not-clean'
    expected = {'pooled-media-not-passed'}
    if gate_name:
        # Evaluate also emits media-missing-or-failed for the absent phase.
        expected |= {f'{gate_name}:procedure-incomplete', f'{gate_name}:not-passed',
                     f'{gate_name}:procedure-error', f'{gate_name}:media-missing-or-failed'}
    if set(failures) != expected:
        return NOT_KNOWN, 'unexplained-failure-code'
    for i, gate in enumerate(gates):
        if gate.get('status') not in ('passed', 'inconclusive') or gate.get('callerStopped') is not True:
            return NOT_KNOWN, 'gate-evidence-not-clean'
        if gate['gate'] == gate_name:
            if gate.get('status') != 'inconclusive' or gate.get('media') is not None:
                return NOT_KNOWN, 'not-a-preparation-refusal'
        elif (gate.get('procedureCompleted') is not True or gate.get('reason', '') != '' or
              gate.get('category', '') != ''):
            return NOT_KNOWN, 'unexplained-gate-refusal'
        elif not clean_media(gate.get('media'), tuple(g for g in GATES[:i + 1] if g != gate_name)):
            return NOT_KNOWN, 'gate-evidence-not-clean'
    pooled = report.get('pooledMedia')
    if not clean_media(pooled, population):
        return NOT_KNOWN, 'pooled-media-not-clean'
    if any(type(pooled.get(k)) is not int or pooled[k] != 0 for k in ('lostCalls', 'duplicatePackets')):
        return NOT_KNOWN, 'media-integrity-failure'
    timing = report.get('timingUndecided')
    allowed = {'metric-undecided', 'clock-coverage-missing'}
    if gate_name:
        allowed = {'metric-undecided', 'trial-count-insufficient'}
    if (not isinstance(timing, list) or (not timing and not gate_name) or any(
            not isinstance(r, dict) or not isinstance(r.get('causes'), list) or not r['causes'] or
            any(not isinstance(c, str) or c not in allowed for c in r['causes']) for r in timing)):
        return NOT_KNOWN, 'unexplained-timing-cause'
    moves, takeovers = pooled.get('qualifiedMoves'), pooled.get('qualifiedTakeovers')
    if (not count(moves) or not count(takeovers) or any(
            not count(pooled.get(k)) for k in
            ('includedPhases', 'droppedPhases', 'expectedCalls', 'completedCalls', 'relayCalls'))):
        return NOT_KNOWN, 'missing-qualification-counts'
    if (pooled.get('completeMedia') is not True or pooled.get('includedPhases') != len(population) or
            pooled.get('droppedPhases') != 0 or pooled.get('expectedCalls') != len(population) or
            pooled.get('completedCalls') != len(population) or
            pooled.get('relayCalls') != int('relay-deploy' in population)):
        return NOT_KNOWN, 'incomplete-media-population'
    if gate_name:
        return 'lease-expired-flake', 'explicit-clock-lease-expired-preparation-refusal'
    if (pooled.get('status') != 'inconclusive' or not 0 < moves < 20 or takeovers < 10 or
            not any(p['passed'] is False and p['checks'] for p in phases)):
        return NOT_KNOWN, 'not-generator-move-shortfall'
    return 'generator-saturation-flake', 'generator-exclusion-interval-max-and-move-shortfall'


def classify_part_r(report):
    """Match one caller stall outside every relay-loss event, with no other cause.

    media.completedCalls counts judge rows, not completed calls. An incomplete
    call instead adds relay-loss-missing to the causes, which must match exactly.
    """
    generator_only = ['relay-loss-generator']
    if (not isinstance(report, dict) or type(report.get('schemaVersion')) is not int or
            report['schemaVersion'] != 1 or report.get('partR') is not True):
        return NOT_KNOWN, 'unsupported-report'
    if (report.get('verdict') != 'failed' or report.get('latched') is not False or
            report.get('cleanup') is not True or
            any(report.get(k) != [] for k in ('errors', 'uncertainties', 'exemptions', 'timingUndecided')) or
            'pooledMedia' not in report or report['pooledMedia'] is not None):
        return NOT_KNOWN, 'not-a-clean-failure'
    if report.get('failures') != ['relay-host-loss:procedure-error', 'relay-host-loss:not-passed',
                                  'relay-host-loss:judge-not-passed']:
        return NOT_KNOWN, 'unexplained-failure-code'
    clock = report.get('clockSelection')
    if not isinstance(clock, dict) or clock.get('cause') != '':
        return NOT_KNOWN, 'clock-evidence-not-clean'
    gates = report.get('gates')
    if not isinstance(gates, list) or len(gates) != 1 or not isinstance(gates[0], dict):
        return NOT_KNOWN, 'gate-count-or-order-differs'
    gate = gates[0]
    media, process = gate.get('media'), gate.get('process')
    if (gate.get('gate') != 'relay-host-loss' or gate.get('status') != 'inconclusive' or
            gate.get('reason') != generator_only[0] or gate.get('category', '') != '' or
            gate.get('procedureCompleted') is not True or gate.get('callerStopped') is not True or
            not isinstance(media, dict) or media.get('status') != 'inconclusive' or
            any(type(media.get(k)) is not int or media[k] != 0 for k in ('failedMetrics', 'decryptionFailures')) or
            not isinstance(process, dict) or not count(process.get('completedSteps')) or
            process['completedSteps'] == 0):
        return NOT_KNOWN, 'gate-evidence-not-clean'
    judged = process.get('relayLoss')
    if (not isinstance(judged, dict) or judged.get('outcome') != 'inconclusive' or
            judged.get('causes') != generator_only):
        return NOT_KNOWN, 'relay-loss-cause-not-generator-only'
    calls = judged.get('calls')
    if not isinstance(calls, list) or len(calls) != 4:
        return NOT_KNOWN, 'relay-loss-call-not-clean'
    for i, call in enumerate(calls):
        if (not isinstance(call, dict) or type(call.get('ordinal')) is not int or call['ordinal'] != i or
                call.get('outcome') != 'inconclusive' or call.get('causes') != generator_only or
                not count(call.get('gapNs')) or not 0 < call['gapNs'] <= 5_000_000_000 or
                not count(call.get('episodeCount')) or not count(call.get('iceRestarts'))):
            return NOT_KNOWN, 'relay-loss-call-not-clean'
        recovered = call['episodeCount'] == 1 and call['iceRestarts'] > 0
        untouched = call['episodeCount'] == 0 and call['iceRestarts'] == 0
        if not (call.get('role') == 'affected' and recovered or call.get('role') == 'unaffected' and untouched):
            return NOT_KNOWN, 'relay-loss-call-not-clean'
    if sum(call['role'] == 'affected' for call in calls) < 2:
        return NOT_KNOWN, 'relay-loss-call-not-clean'
    generator = judged.get('generator')
    checks = generator.get('checks') if isinstance(generator, dict) else None
    if (not isinstance(checks, list) or not count(generator.get('samples')) or generator['samples'] == 0 or
            type(generator.get('inlineSamples')) is not int or
            generator['inlineSamples'] != generator['samples'] or
            any(not isinstance(c, dict) for c in checks) or
            [c.get('rule') for c in checks] != ['generator-skipped-percent-max', 'generator-flagged-percent-max']):
        return NOT_KNOWN, 'generator-evidence-not-clean'
    for check in checks:
        if (type(check.get('observed')) not in (int, float) or type(check.get('limit')) not in (int, float) or
                check['limit'] != 1 or not 1 < check['observed'] <= 100 or
                type(check.get('count')) is not int or check['count'] != 1 or
                type(check.get('eventOverlaps')) is not int or check['eventOverlaps'] != 0):
            return NOT_KNOWN, 'generator-evidence-not-clean'
    # The judge computes the flagged share from these counters.
    flagged, media_ns = generator.get('flaggedNs'), generator.get('mediaNs')
    if (not count(flagged) or not count(media_ns) or not 0 < flagged <= media_ns or
            generator.get('flaggedPercent') != checks[1]['observed'] or
            not math.isclose(100 * flagged / media_ns, checks[1]['observed'], rel_tol=1e-9)):
        return NOT_KNOWN, 'generator-evidence-not-clean'
    return 'relay-loss-generator-flake', 'one-generator-stall-outside-relay-loss-events'


# Jobs that leave a report, with the rule for that report.
JOBS = {'rehearsal': classify, 'part-r': classify_part_r}


def classify_directory(directory, rule=classify):
    try:
        report, _ = SUMMARY.load(directory, 'report.json')
    except RecursionError:
        return NOT_KNOWN, 'report-missing-or-malformed'
    if report is None:
        return NOT_KNOWN, 'report-missing-or-malformed'
    return rule(report)


def classify_run(root, failed_jobs):
    """Every failed job needs its own known signature; each report is in root/<job>.

    Two failed jobs with one name share a report, which cannot explain both.
    """
    if (not isinstance(failed_jobs, list) or not failed_jobs or
            any(not isinstance(job, str) or job not in JOBS for job in failed_jobs) or
            len(set(failed_jobs)) != len(failed_jobs)):
        return NOT_KNOWN, 'unexplained-failed-job'
    found = []
    for job in failed_jobs:
        signature, reason = classify_directory(root / job, JOBS[job])
        if signature == NOT_KNOWN:
            return NOT_KNOWN, reason
        found.append((signature, reason))
    return tuple(' '.join(values) for values in zip(*found))


def main():
    signature, reason = classify_run(Path(sys.argv[1]), json.loads(sys.argv[2]))
    print(f'signature={signature}\nreason={reason}')
    if os.environ.get('GITHUB_STEP_SUMMARY'):
        with open(os.environ['GITHUB_STEP_SUMMARY'], 'a', encoding='utf-8') as output:
            output.write(f'## Operator rehearsal automatic rerun\n\n{signature}: {reason}\n')


if __name__ == '__main__':
    main()
