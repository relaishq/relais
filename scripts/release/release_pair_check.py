#!/usr/bin/env python3
"""Release check: run the pair drill for one release candidate.

usage: release_pair_check.py <candidate-version> <candidate-archive-dir> <work-dir>

The candidate's compatibility policy decides the pairs. Each nominated tested
peer is fetched from its published release and must pass every drill in
pair-drill.sh. With no nominated peer, the newest published release older than
the candidate must be refused (unsupported_pair) before any process changes.
That release comes from every published release; when none is older, the check
fails unless no release has been published at all.
"""
import json
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
RELEASE_TAG = re.compile(r'^v(\d+)\.(\d+)\.(\d+)$')


def nominated_peers(policy):
    """Tested peers other than the candidate itself, in policy order."""
    return [peer for peer in policy['tested_peers'] if peer != 'self']


def core(version):
    """Numeric major, minor and patch, ignoring prerelease and build metadata."""
    return tuple(int(part) for part in re.split(r'[-+]', version.removeprefix('v'), maxsplit=1)[0].split('.'))


def newest_older(candidate, tags):
    """The newest plain release tag whose version is below the candidate's.

    A prerelease candidate (0.5.1-rc.1) is newer than 0.5.0 and older than
    0.5.1, so a published release with the same core is never older.
    """
    older = [tag for tag in tags if RELEASE_TAG.match(tag) and core(tag) < core(candidate)]
    return max(older, key=core).removeprefix('v') if older else None


def published_tags():
    """Every published, non-prerelease release tag, across all result pages."""
    return subprocess.run(
        ['gh', 'api', '--paginate', 'repos/{owner}/{repo}/releases',
         '--jq', '.[] | select(.draft | not) | select(.prerelease | not) | .tag_name'],
        check=True, capture_output=True, text=True,
    ).stdout.split()


def refusal_target(candidate, tags):
    """The release the candidate must refuse, or None for the very first release."""
    previous = newest_older(candidate, tags)
    if previous is None and any(RELEASE_TAG.match(tag) for tag in tags):
        raise SystemExit(f'no published release is older than {candidate}; refusing to skip the pair check')
    return previous


def run(*args):
    print('+', ' '.join(args), flush=True)
    subprocess.run(args, check=True, cwd=ROOT)


def main(argv):
    if len(argv) != 4:
        sys.exit(__doc__)
    candidate, archives, work = argv[1].removeprefix('v'), argv[2], Path(argv[3])
    peers = nominated_peers(json.loads((ROOT / 'scripts/release/compatibility-policy.json').read_text()))
    for peer in peers:
        run('scripts/release/pair-archives.sh', 'fetch', peer, str(work / peer))
        run('scripts/release/pair-drill.sh', str(work / peer), archives)
    if peers:
        return
    previous = refusal_target(candidate, published_tags())
    if previous is None:
        print(f'{candidate} is the first published release; nothing to pair')
        return
    print(f'{candidate} nominates no tested peer: {previous} must be refused before any process changes')
    run('scripts/release/pair-archives.sh', 'fetch', previous, str(work / previous))
    run('make', 'release-pair', f'PAIR_A={work / previous}', f'PAIR_B={archives}', 'PAIR_FLAGS=-pair-expect-refusal unsupported_pair')


if __name__ == '__main__':
    main(sys.argv)
