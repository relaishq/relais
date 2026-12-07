#!/usr/bin/env python3
"""Print the Go packages a change can break: changed packages and every package that imports them.

A package's own tests are not enough. Process tests in cmd/ exercise pkg/ code, and
inventory tests read docs that another change edits. This lists:

- each package that contains a changed file (or a changed testdata file),
- each package whose test files name a changed non-Go file (for example docs/api_reference.md),
- every package that imports any of those, directly or transitively, including through tests.

Usage: affected_packages.py [BASE]   (default origin/main; compares BASE...HEAD plus the working tree)
"""
import json
import subprocess
import sys
from pathlib import Path

# The call harness has its own targets (test-harness*); test-unit leaves it out too.
EXCLUDED = {'github.com/relaishq/relais/pkg/callharness'}


def git_changes(base):
    def lines(*args):
        out = subprocess.run(['git', *args], check=True, capture_output=True, text=True).stdout
        return [line for line in out.splitlines() if line]
    return set(lines('diff', '--name-only', f'{base}...HEAD')) | set(lines('diff', '--name-only', 'HEAD')) | set(
        lines('ls-files', '--others', '--exclude-standard'))


def go_packages():
    out = subprocess.run(['go', 'list', '-json', './...'], check=True, capture_output=True, text=True).stdout
    decoder, packages, at = json.JSONDecoder(), [], 0
    while at < len(out):
        while at < len(out) and out[at].isspace():
            at += 1
        if at == len(out):
            break
        value, at = decoder.raw_decode(out, at)
        packages.append(value)
    return packages


def affected(changed, packages, root):
    """Return sorted import paths affected by changed repository-relative paths."""
    by_dir = {str(Path(p['Dir']).relative_to(root)): p for p in packages}
    seeds = set()
    other = []
    for path in changed:
        parts = Path(path).parts
        owner = None
        for n in range(len(parts) - 1, -1, -1):
            candidate = str(Path(*parts[:n])) if n else '.'
            if candidate in by_dir:
                owner = by_dir[candidate]
                break
        if path.endswith('.go') or (owner and 'testdata' in parts):
            if owner:
                seeds.add(owner['ImportPath'])
        else:
            other.append(path)
    for p in packages:
        for name in p.get('TestGoFiles', []) + p.get('XTestGoFiles', []):
            source = (Path(p['Dir']) / name).read_text(errors='replace')
            if any(path in source for path in other):
                seeds.add(p['ImportPath'])
    importers = {}
    for p in packages:
        for dep in set(p.get('Imports', []) + p.get('TestImports', []) + p.get('XTestImports', [])):
            importers.setdefault(dep, set()).add(p['ImportPath'])
    result, queue = set(seeds), list(seeds)
    while queue:
        for importer in importers.get(queue.pop(), ()):
            if importer not in result:
                result.add(importer)
                queue.append(importer)
    return sorted(result - EXCLUDED)


def main():
    base = sys.argv[1] if len(sys.argv) > 1 else 'origin/main'
    root = Path(subprocess.run(['git', 'rev-parse', '--show-toplevel'], check=True, capture_output=True,
                               text=True).stdout.strip())
    print('\n'.join(affected(git_changes(base), go_packages(), root)))


if __name__ == '__main__':
    main()
