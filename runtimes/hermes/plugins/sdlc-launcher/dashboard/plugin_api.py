"""Profile-scoped API; the browser can never supply a command or a model."""

from concurrent.futures import Future, ThreadPoolExecutor
from dataclasses import dataclass
import json
from pathlib import Path
import subprocess
import sys
from threading import Lock
from time import monotonic
from typing import Literal
from uuid import uuid4

from fastapi import APIRouter, HTTPException
from pydantic import BaseModel, ConfigDict, Field


router = APIRouter()
AGENCY = Path(__file__).resolve().parents[5]
FLAGS = {'preview': '--resolve', 'dry-run': '--dry-run', 'review': '--review'}
POOL = ThreadPoolExecutor(max_workers=1, thread_name_prefix='sdlc-launch')
LOCK = Lock()
RUNS = {}
PLANS = {}


@dataclass(frozen=True)
class Run:
    future: Future[dict]
    target: str
    mode: str


class TargetInput(BaseModel):
    model_config = ConfigDict(extra='forbid')
    target: str = Field(min_length=1, max_length=160)


class RunInput(TargetInput):
    mode: Literal['dry-run', 'review']


class DevelopInput(BaseModel):
    model_config = ConfigDict(extra='forbid')
    target: str = Field(pattern=r'^https://github\.com/rustyeddy/(strategies|trader)/issues/[1-9][0-9]{0,9}$')


class CleanupConfirmation(BaseModel):
    model_config = ConfigDict(extra='forbid')
    token: str = Field(pattern=r'^[a-f0-9]{32}$')


def invoke(mode, target):
    return invoke_script('sdlc_launch.py', [FLAGS[mode], '--', target])


def invoke_script(script, args):
    try:
        response = subprocess.run(
            [sys.executable, '-B', str(AGENCY / 'launcher' / script), *args],
            cwd=AGENCY, capture_output=True, text=True, timeout=1800 if script == 'sdlc_develop.py' else 145,
        )
        if response.returncode:
            for line in reversed(response.stderr.splitlines()):
                for prefix in ('SDLC preflight stopped: ', 'SDLC cleanup stopped: ', 'SDLC development stopped: '):
                    if line.startswith(prefix):
                        return {'error': line.removeprefix(prefix)[:800]}
            return {'error': 'Launcher failed before it returned a result.'}
        return json.loads(response.stdout)
    except subprocess.TimeoutExpired:
        return {'error': 'The launcher timed out.'}
    except (OSError, ValueError):
        return {'error': 'The SDLC launcher could not be read or started.'}


@router.post('/preview')
def preview(payload: TargetInput):
    result = invoke('preview', payload.target)
    if 'error' in result:
        raise HTTPException(422, detail=result['error'])
    return result


@router.post('/runs', status_code=202)
def start(payload: RunInput):
    with LOCK:
        run_id = enqueue(payload.mode, payload.target, invoke, payload.mode, payload.target)
    return {'run_id': run_id}


@router.post('/develop', status_code=202)
def develop(payload: DevelopInput):
    with LOCK:
        run_id = enqueue('develop-local', payload.target, invoke_script, 'sdlc_develop.py',
                         ['--', payload.target])
    return {'run_id': run_id}


@router.post('/develop/resume', status_code=202)
def resume_development(payload: DevelopInput):
    with LOCK:
        run_id = enqueue('develop-local', payload.target, invoke_script, 'sdlc_develop.py',
                         ['--resume', '--', payload.target])
    return {'run_id': run_id}


@router.get('/develop/resumable')
def resumable_development():
    result = invoke_script('sdlc_develop.py', ['--list-resumable'])
    if 'error' in result:
        raise HTTPException(503, detail=result['error'])
    return result


def enqueue(mode, target, worker, *args):
    # All callers hold LOCK; cleanup cannot overlap another runner operation.
    if any(not run.future.done() for run in RUNS.values()):
        raise HTTPException(409, detail='An SDLC run is already active.')
    if len(RUNS) >= 12:
        RUNS.pop(next(iter(RUNS)))
    run_id = uuid4().hex
    RUNS[run_id] = Run(POOL.submit(worker, *args), target, mode)
    return run_id


@router.post('/cleanup/preview')
def cleanup_preview(payload: TargetInput):
    plan = invoke_script('sdlc_cleanup.py', ['--preview', '--', payload.target])
    if 'error' in plan:
        raise HTTPException(422, detail=plan['error'])
    if plan['state'] != 'ready':
        return plan
    with LOCK:
        now = monotonic()
        for token, record in list(PLANS.items()):
            if record[0] <= now:
                del PLANS[token]
        if len(PLANS) >= 12:
            PLANS.pop(next(iter(PLANS)))
        token = uuid4().hex
        PLANS[token] = (now + 300, plan['url'], plan['fingerprint'])
    return {**plan, 'token': token}


@router.post('/cleanup/apply', status_code=202)
def cleanup_apply(payload: CleanupConfirmation):
    with LOCK:
        record = PLANS.get(payload.token)
        if record is None or record[0] <= monotonic():
            PLANS.pop(payload.token, None)
            raise HTTPException(409, detail='Cleanup preview expired or was already used. Preview again.')
        _, target, fingerprint = record
        run_id = enqueue('cleanup-only', target, invoke_script, 'sdlc_cleanup.py', ['--apply', fingerprint, '--', target])
        del PLANS[payload.token]
    return {'run_id': run_id}


def describe_run(run_id, run):
    info = {'run_id': run_id, 'requested_target': run.target, 'mode': run.mode}
    if not run.future.done():
        return {**info, 'state': 'running'}
    result = run.future.result()
    return {**info, **result, 'state': 'failed' if 'error' in result else 'finished'}


@router.get('/runs/latest')
def latest():
    with LOCK:
        run_id = next(reversed(RUNS), None)
        run = RUNS[run_id] if run_id is not None else None
    return {'state': 'idle'} if run is None else describe_run(run_id, run)


@router.get('/runs/{run_id}')
def status(run_id: str):
    with LOCK:
        run = RUNS.get(run_id)
    if run is None:
        raise HTTPException(404, detail='Run not found.')
    return describe_run(run_id, run)