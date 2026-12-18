#!/usr/bin/env python3
"""Deterministic SDLC cleanup for merged same-repository PRs; no GitHub writes."""

import argparse
from dataclasses import asdict, dataclass
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

from sdlc_launch import LaunchError, REPOS, parse_target


class CleanupError(LaunchError):
    pass


@dataclass(frozen=True)
class PR:
    repo: str
    number: int
    url: str
    state: str
    base: str
    branch: str
    head: str
    merge: str | None


def command(args):
    try:
        env = {k: v for k, v in os.environ.items() if k not in {'GIT_DIR', 'GIT_WORK_TREE', 'GIT_INDEX_FILE', 'GIT_COMMON_DIR'}}
        return subprocess.run(args, text=True, capture_output=True, timeout=20, env={**env, 'GIT_OPTIONAL_LOCKS': '0'})
    except (OSError, subprocess.SubprocessError) as exc:
        raise CleanupError(f'{args[0]} could not complete ({type(exc).__name__}).') from exc


def checked(args):
    done = command(args)
    if done.returncode:
        raise CleanupError(f'{args[0]} refused {next((x for x in args if x in {"switch", "merge", "remove", "branch", "fetch"}), "verification")}.')
    return done.stdout.strip()


def oid(value):
    return isinstance(value, str) and re.fullmatch(r'[0-9a-f]{40}', value) is not None


def github_pr(text):
    alias, number, kind = parse_target(text)
    if kind == 'issue':
        raise CleanupError('Local cleanup requires a pull request, not an issue.')
    repo = REPOS[alias]
    fields = 'url,state,baseRefName,headRefName,headRefOid,mergeCommit,headRepository,headRepositoryOwner,isCrossRepository'
    row = json.loads(checked(['gh', 'pr', 'view', str(number), '-R', repo, '--json', fields]))
    url = f'https://github.com/{repo}/pull/{number}'
    owner, name = repo.split('/')
    if (row.get('url') != url or row.get('isCrossRepository') is not False
            or (row.get('headRepository') or {}).get('name') != name
            or (row.get('headRepositoryOwner') or {}).get('login') != owner):
        raise CleanupError('Cannot verify a same-repository PR and its identity.')
    pr = PR(repo, number, url, row['state'], row['baseRefName'], row['headRefName'], row['headRefOid'],
            (row.get('mergeCommit') or {}).get('oid'))
    return pr, Path.home() / 'src' / alias


class Cleanup:
    def __init__(self, checkout, pr, expected_origins=None):
        self.checkout = Path(checkout).resolve()
        self.pr = pr
        if (pr.base != 'main' or not pr.branch or pr.branch == pr.base or pr.branch.startswith('-')
                or not oid(pr.head)):
            raise CleanupError('Expected a safe topic branch, exact head, and main as base.')
        self.git('check-ref-format', f'refs/heads/{pr.branch}')
        allowed = expected_origins if expected_origins is not None else {
            f'git@github.com:{pr.repo}', f'https://github.com/{pr.repo}', f'ssh://git@github.com/{pr.repo}'}
        origins = self.git('remote', 'get-url', '--all', 'origin').splitlines()
        if len(origins) != 1 or origins[0].removesuffix('.git') not in {s.removesuffix('.git') for s in allowed}:
            raise CleanupError('Retained checkout origin does not match the PR repository.')
        if Path(self.git('rev-parse', '--show-toplevel')).resolve() != self.checkout:
            raise CleanupError('Retained checkout is not a Git worktree root.')
        common = Path(self.git('rev-parse', '--path-format=absolute', '--git-common-dir')).resolve()
        self.record_path = common / 'sdlc-cleanup' / f'{pr.number}.json'

    def args(self, *args, cwd=None):
        return ['git', '-C', str(cwd or self.checkout), '-c', 'core.hooksPath=/dev/null', *args]

    def git(self, *args, cwd=None):
        return checked(self.args(*args, cwd=cwd))

    def ref(self, name):
        done = command(self.args('rev-parse', '--verify', '--quiet', name))
        if done.returncode == 1:
            return None
        value = done.stdout.strip()
        if done.returncode or not oid(value):
            raise CleanupError(f'Could not verify {name}.')
        return value

    def worktrees(self):
        return [dict(item.partition(' ')[::2] for item in block.split('\0') if item)
                for block in self.git('worktree', 'list', '--porcelain', '-z').split('\0\0') if block]

    def ownership(self):
        if not self.record_path.exists():
            return None
        try:
            row = json.loads(self.record_path.read_text())
            if any(row.get(k) != v for k, v in dict(repo=self.pr.repo, number=self.pr.number,
                                                    branch=self.pr.branch, head=self.pr.head).items()):
                raise CleanupError('Ownership record does not match this PR and exact head.')
            if not Path(row['worktree']).is_absolute():
                raise ValueError('non-absolute path')
            return Path(row['worktree'])
        except (OSError, ValueError, TypeError, KeyError, AttributeError) as exc:
            raise CleanupError('Cannot read the cleanup ownership record.') from exc

    def record(self, worktree):
        """Trusted coordinator handoff only; never expose this to the desktop form."""
        path = Path(worktree).resolve(strict=True)
        branch = f'refs/heads/{self.pr.branch}'
        if path == self.checkout or not any(w.get('worktree') == str(path) and w.get('branch') == branch
                                             and w.get('HEAD') == self.pr.head and 'locked' not in w
                                             for w in self.worktrees()):
            raise CleanupError('Cannot record an unverified SDLC worktree and exact head.')
        row = dict(repo=self.pr.repo, number=self.pr.number, branch=self.pr.branch, head=self.pr.head, worktree=str(path))
        if self.record_path.exists():
            previous = json.loads(self.record_path.read_text())
            if any(previous.get(key) != row[key] for key in ('repo', 'number', 'branch', 'worktree')):
                raise CleanupError('Existing ownership record names different artifacts.')
        self.record_path.parent.mkdir(mode=0o700, exist_ok=True)
        with tempfile.NamedTemporaryFile(mode='w', dir=self.record_path.parent, delete=False) as handle:
            json.dump(row, handle)
        Path(handle.name).replace(self.record_path)

    def ancestor(self, before, after, *, network):
        if before == after:
            return True
        local = command(self.args('merge-base', '--is-ancestor', before, after)).returncode
        if local in (0, 1):
            return local == 0
        if not network:
            raise CleanupError('Cannot verify ancestry locally after fetch.')
        row = json.loads(checked(['gh', 'api', f'repos/{self.pr.repo}/compare/{before}...{after}']))
        return row.get('status') in {'ahead', 'identical'} and (row.get('merge_base_commit') or {}).get('sha') == before

    def remote_refs(self):
        wants = ('refs/heads/main', f'refs/heads/{self.pr.branch}')
        refs = {}
        for line in self.git('ls-remote', '--heads', 'origin', *wants).splitlines():
            value, _, ref = line.partition('\t')
            if ref in wants and oid(value):
                refs[ref] = value
        if wants[1] in refs:
            raise CleanupError('The remote topic branch still exists; local cleanup will not delete it on GitHub.')
        if wants[0] not in refs:
            raise CleanupError('Unable to verify remote main.')
        return refs[wants[0]]

    def preview(self):
        pr = self.pr
        if pr.state != 'MERGED' or not oid(pr.merge):
            raise CleanupError('Cleanup is only available for a verified merged PR.')
        remote = self.remote_refs()
        local = self.ref('refs/heads/main')
        branch = self.ref(f'refs/heads/{pr.branch}')
        tracking = self.ref(f'refs/remotes/origin/{pr.branch}')
        worktrees = self.worktrees()
        linked = [w for w in worktrees if w.get('branch') == f'refs/heads/{pr.branch}']
        path = self.ownership()
        result = {**asdict(pr), 'checkout': str(self.checkout), 'main_before': local, 'remote_main': remote,
                  'worktree': str(path) if path else None, 'remove_worktree': bool(linked),
                  'remove_branch': branch is not None, 'remove_tracking_ref': tracking is not None}
        if not linked and not branch and not tracking and (path is None or not os.path.lexists(path)):
            return {**result, 'state': 'already-clean'}
        if path is None:
            raise CleanupError('No verified SDLC ownership record; no local artifacts will be removed.')
        if path == self.checkout or path.resolve() != path or len(linked) > 1:
            raise CleanupError('Recorded worktree path changed or is not uniquely owned.')
        if linked and (linked[0].get('worktree') != str(path) or linked[0].get('HEAD') != pr.head
                       or 'locked' in linked[0] or 'prunable' in linked[0]):
            raise CleanupError('Registered worktree does not match the recorded ownership and exact head.')
        if not linked and os.path.lexists(path):
            raise CleanupError('Recorded path is occupied but not registered to the expected branch.')
        if any(value is not None and value != pr.head for value in (branch, tracking)):
            raise CleanupError('A local topic ref moved since the merged head.')
        if linked and self.git('status', '--porcelain=v1', '--untracked-files=all', '--ignored', cwd=path):
            raise CleanupError('The PR worktree is dirty, including untracked or ignored files.')
        if self.git('status', '--porcelain=v1', '--untracked-files=all'):
            raise CleanupError('The retained checkout is dirty; no stash or reset is permitted.')
        if any(w.get('branch') == 'refs/heads/main' and w.get('worktree') != str(self.checkout) for w in worktrees):
            raise CleanupError('main is checked out in another worktree.')
        current = self.git('symbolic-ref', '--short', 'HEAD')
        if not local or not self.ancestor(local, remote, network=True):
            raise CleanupError('Local main cannot be fast-forwarded to remote main.')
        if any(not self.ancestor(sha, remote, network=True) for sha in (pr.head, pr.merge)):
            raise CleanupError('Remote main does not retain the verified merged head and merge commit.')
        result.update(state='ready', current_branch=current)
        raw = json.dumps(result, sort_keys=True, separators=(',', ':')).encode()
        return {**result, 'fingerprint': hashlib.sha256(raw).hexdigest()}

    def apply(self, fingerprint):
        plan = self.preview()
        if plan['state'] != 'ready' or plan['fingerprint'] != fingerprint:
            raise CleanupError('Cleanup preview changed. Preview again before confirming.')
        completed = []
        try:
            self.git('fetch', '--no-tags', 'origin', 'refs/heads/main')
            remote = self.git('rev-parse', 'FETCH_HEAD')
            if remote != plan['remote_main'] or self.preview() != plan:
                raise CleanupError('Cleanup preview changed during fetch. Preview again before confirming.')
            if any(not self.ancestor(sha, remote, network=False) for sha in (plan['main_before'], self.pr.head, self.pr.merge)):
                raise CleanupError('Local ancestry verification failed after fetch.')
            self.git('switch', '--no-overwrite-ignore', 'main')
            completed.append('switched to main')
            self.git('merge', '--ff-only', '--no-overwrite-ignore', remote)
            if self.ref('refs/heads/main') != remote:
                raise CleanupError('Could not verify updated main.')
            completed.append('verified main at the approved tip')
            if plan['remove_worktree']:
                path = plan['worktree']
                if (self.git('rev-parse', 'HEAD', cwd=path) != self.pr.head
                        or self.git('symbolic-ref', '--short', 'HEAD', cwd=path) != self.pr.branch
                        or self.git('status', '--porcelain=v1', '--untracked-files=all', '--ignored', cwd=path)):
                    raise CleanupError('The PR worktree changed after preview.')
                self.git('worktree', 'remove', path)
                if os.path.lexists(path) or any(w.get('worktree') == path for w in self.worktrees()):
                    raise CleanupError('Could not verify worktree removal.')
                completed.append(f'removed worktree {path}')
            refs = ((plan['remove_branch'], f'refs/heads/{self.pr.branch}', ('branch', '-d', '--', self.pr.branch)),
                    (plan['remove_tracking_ref'], f'refs/remotes/origin/{self.pr.branch}',
                     ('update-ref', '-d', f'refs/remotes/origin/{self.pr.branch}', self.pr.head)))
            for remove, ref, args in refs:
                if remove:
                    if self.ref(ref) != self.pr.head:
                        raise CleanupError(f'{ref} moved after preview.')
                    self.git(*args)
                    if self.ref(ref) is not None:
                        raise CleanupError(f'Could not verify removal of {ref}.')
                    completed.append(f'removed {ref}')
        except CleanupError as exc:
            raise CleanupError(f'{exc} Completed: {"; ".join(completed) if completed else "no checkout updates or removals"}.') from exc
        return {**plan, 'state': 'cleaned', 'main_after': remote, 'completed': completed}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--preview', action='store_true')
    mode.add_argument('--apply', metavar='FINGERPRINT')
    mode.add_argument('--record-owned-worktree', metavar='PATH')
    parser.add_argument('target', nargs='+')
    args = parser.parse_args()
    try:
        pr, checkout = github_pr(' '.join(args.target))
        cleanup = Cleanup(checkout, pr)
        if args.record_owned_worktree:
            if pr.state != 'OPEN':
                raise CleanupError('Record worktree ownership while the workflow PR is open, before merging.')
            cleanup.record(args.record_owned_worktree)
            result = {'recorded': str(cleanup.record_path), 'head': pr.head, 'url': pr.url}
        else:
            result = cleanup.apply(args.apply) if args.apply else cleanup.preview()
    except (LaunchError, ValueError, KeyError, OSError) as exc:
        parser.exit(1, f'SDLC cleanup stopped: {exc}\n')
    print(json.dumps(result, indent=2))


if __name__ == '__main__':
    main()
