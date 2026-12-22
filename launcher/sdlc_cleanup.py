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

from sdlc_launch import LaunchError, load_repos, parse_target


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


def github_pr(text, repos=None):
    repos = load_repos() if repos is None else repos
    alias, number, kind = parse_target(text, repos)
    if kind == 'issue':
        raise CleanupError('Local cleanup requires a pull request, not an issue.')
    repo = repos[alias].repo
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
    return pr, repos[alias].checkout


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

    def commit_shape(self, sha, *, network):
        result = command(self.args('show', '-s', '--format=%H %T %P', sha))
        if not result.returncode:
            identity, tree, *parents = result.stdout.split()
        elif network:
            row = json.loads(checked(['gh', 'api', f'repos/{self.pr.repo}/commits/{sha}']))
            identity, tree = row['sha'], row['commit']['tree']['sha']
            parents = [item['sha'] for item in row['parents']]
        else:
            raise CleanupError('Could not verify the squash commit locally after fetch.')
        if identity != sha or not oid(tree) or not all(map(oid, parents)):
            raise CleanupError('Could not verify exact commit trees and parents.')
        return tree, parents

    def branch_proof(self, remote, *, network):
        pr = self.pr
        if self.ancestor(pr.head, remote, network=network):
            return 'ancestor'
        merge_tree, parents = self.commit_shape(pr.merge, network=network)
        head_tree, _ = self.commit_shape(pr.head, network=network)
        if (len(parents) == 1 and merge_tree == head_tree
                and self.ancestor(parents[0], pr.head, network=network)):
            return 'squash-tree-match'
        raise CleanupError('The topic history is not an ancestor and an exact squash tree match cannot be proven; local branch retained.')

    def retained_edits(self):
        status = command(self.args('status', '--porcelain=v1', '-z', '--no-renames', '--untracked-files=all'))
        if status.returncode:
            raise CleanupError('Could not read the retained checkout status.')
        paths = {}
        for entry in status.stdout.split('\0'):
            if not entry:
                continue
            name = entry[3:]
            path = self.checkout / name
            if path.is_symlink():
                value = 'link:' + os.readlink(path)
            elif path.is_file():
                with path.open('rb') as stream:
                    value = hashlib.file_digest(stream, 'sha256').hexdigest()
            else:
                value = 'absent' if not path.exists() else f'mode:{path.stat().st_mode}'
            index = self.git('ls-files', '--stage', '--', name) if entry[0] not in ' ?' else ''
            paths[name] = (entry[:2], value, index)
        return paths

    def incoming_paths(self, before, after):
        if before == after:
            return set()
        diff = command(self.args('diff', '--name-only', '--no-renames', '-z', before, after, '--'))
        if not diff.returncode:
            return set(diff.stdout.split('\0')) - {''}
        compared = json.loads(checked(['gh', 'api', f'repos/{self.pr.repo}/compare/{before}...{after}']))
        files = compared.get('files')
        if not isinstance(files, list) or len(files) >= 300:
            raise CleanupError('Cannot verify the complete incoming file list; local edits were preserved.')
        return {name for row in files for name in (row['filename'], row.get('previous_filename')) if name}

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
        if not linked and not branch and not tracking and (path is None or not os.path.lexists(path)) and (path is None or local == remote):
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
        if any(w.get('branch') == 'refs/heads/main' and w.get('worktree') != str(self.checkout) for w in worktrees):
            raise CleanupError('main is checked out in another worktree.')
        current = self.git('symbolic-ref', '--short', 'HEAD')
        if not local or not self.ancestor(local, remote, network=True):
            raise CleanupError('Local main cannot be fast-forwarded to remote main.')
        if not self.ancestor(pr.merge, remote, network=True):
            raise CleanupError('Remote main does not retain the verified merge commit.')
        proof = self.branch_proof(remote, network=True) if branch is not None else 'already-absent'
        edits = self.retained_edits()
        if edits and current != 'main':
            raise CleanupError('The retained checkout has local changes off main; will not switch branches.')
        incoming = self.incoming_paths(local, remote) if edits else set()
        if any(a == b or a.startswith(b + '/') or b.startswith(a + '/') for a in edits for b in incoming):
            raise CleanupError('Incoming main changes overlap local edits; no checkout updates or removals were made.')
        edits_hash = hashlib.sha256(json.dumps(edits, sort_keys=True).encode()).hexdigest()
        result.update(state='ready', current_branch=current, branch_proof=proof,
                      preserved_local_paths=len(edits), local_edits_fingerprint=edits_hash)
        raw = json.dumps(result, sort_keys=True, separators=(',', ':')).encode()
        return {**result, 'fingerprint': hashlib.sha256(raw).hexdigest()}

    def apply(self, fingerprint):
        plan = self.preview()
        if plan['state'] != 'ready' or plan['fingerprint'] != fingerprint:
            raise CleanupError('Cleanup preview changed. Preview again before confirming.')
        completed = []
        try:
            before_edits = self.retained_edits()
            self.git('fetch', '--no-tags', 'origin', 'refs/heads/main')
            remote = self.git('rev-parse', 'FETCH_HEAD')
            if remote != plan['remote_main'] or self.preview() != plan:
                raise CleanupError('Cleanup preview changed during fetch. Preview again before confirming.')
            if any(not self.ancestor(sha, remote, network=False) for sha in (plan['main_before'], self.pr.merge)):
                raise CleanupError('Local ancestry verification failed after fetch.')
            if plan['remove_branch'] and self.branch_proof(remote, network=False) != plan['branch_proof']:
                raise CleanupError('Local branch proof changed after fetch.')
            if plan['current_branch'] != 'main':
                self.git('switch', '--no-overwrite-ignore', 'main')
                completed.append('switched to main')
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
            topic = f'refs/heads/{self.pr.branch}'
            if plan['remove_branch'] and any(w.get('branch') == topic for w in self.worktrees()):
                raise CleanupError('The local topic branch is still checked out.')
            refs = ((plan['remove_branch'], topic, ('update-ref', '--no-deref', '-d', topic, self.pr.head)),
                    (plan['remove_tracking_ref'], f'refs/remotes/origin/{self.pr.branch}',
                     ('update-ref', '--no-deref', '-d', f'refs/remotes/origin/{self.pr.branch}', self.pr.head)))
            for remove, ref, args in refs:
                if remove:
                    if self.ref(ref) != self.pr.head:
                        raise CleanupError(f'{ref} moved after preview.')
                    self.git(*args)
                    if self.ref(ref) is not None:
                        raise CleanupError(f'Could not verify removal of {ref}.')
                    completed.append(f'removed {ref}')
            if self.ref('refs/heads/main') != plan['main_before'] or self.retained_edits() != before_edits:
                raise CleanupError('Local main or its edits changed during cleanup; no fast-forward attempted.')
            self.git('merge', '--ff-only', '--no-overwrite-ignore', remote)
            if self.ref('refs/heads/main') != remote or self.retained_edits() != before_edits:
                raise CleanupError('Could not verify updated main and preserved local edits.')
            completed.append('verified main at the approved tip')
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
