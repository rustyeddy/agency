import { Button, Input, PALETTE_AREA, ROUTES_AREA, SIDEBAR_PROFILE_GROUP_HEADER_AREA, host, useQuery, useValue } from '@hermes/plugin-sdk'
import { useState } from 'react'
import { jsx, jsxs } from 'react/jsx-runtime'

const route = '/sdlc-launcher'
const paneKey = 'sdlc-launcher:runner'
const paneId = `plugin-workspace:${paneKey}`

function RunnerSurface({ request }) {
  const profile = useValue(host.state.focusedSessionProfile)
  const connection = useValue(host.state.connectionId)
  if (profile !== 'sdlc') {
    return jsx('p', { className: 'p-4 text-muted-foreground', children: 'Select an SDLC chat to view the runner. Leaving this panel does not stop a run.' })
  }
  return jsx(Launcher, { request, connection }, connection ?? 'local')
}

function Launcher({ request, connection }) {
  const [text, setText] = useState('')
  const [target, setTarget] = useState(null)
  const [cleanup, setCleanup] = useState(null)
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  const latest = useQuery({
    queryKey: ['sdlc-launcher', 'latest-run', connection, 'sdlc'],
    queryFn: () => request('/runs/latest'),
    refetchOnMount: 'always',
    refetchInterval: query => query.state.data?.state === 'running' ? 2200 : false,
    retry: false,
  })
  const run = latest.data
  const busy = pending || run?.state === 'running'
  async function action(mode) {
    setPending(true); setError('')
    try {
      if (mode === 'preview') {
        setTarget(null)
        setCleanup(null)
        setTarget(await request('/preview', { method: 'POST', body: { target: text } }))
      } else if (mode === 'cleanup-preview') {
        setCleanup(null)
        setCleanup(await request('/cleanup/preview', { method: 'POST', body: { target: target.url } }))
      } else if (mode === 'cleanup-apply') {
        const token = cleanup.token
        setCleanup(null)
        await request('/cleanup/apply', { method: 'POST', body: { token } })
        await latest.refetch()
      } else {
        await request('/runs', { method: 'POST', body: { target: target.url, mode } })
        await latest.refetch()
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setPending(false)
    }
  }
  return jsxs('section', { className: 'h-full min-w-0 overflow-auto p-4 space-y-4', children: [
    jsx('h1', { className: 'text-xl font-semibold', children: 'Start SDLC Run' }),
    jsx('p', { className: 'text-muted-foreground', children: 'Preview an issue or PR. Review open PRs or clean up locally after a merge.' }),
    jsxs('form', { onSubmit: e => { e.preventDefault(); if (text.trim() && !busy) void action('preview') }, className: 'flex flex-wrap gap-2', children: [
      jsx(Input, { 'aria-label': 'GitHub target', placeholder: 'strategies 72', value: text, disabled: busy, maxLength: 160,
        onChange: e => { setText(e.target.value); setTarget(null); setCleanup(null); setError('') }, className: 'max-w-sm' }),
      jsx(Button, { type: 'submit', disabled: busy || !text.trim(), children: 'Preview target' })
    ] }),
    target && jsxs('section', { className: 'space-y-2', children: [
      jsx('div', { className: 'font-medium', children: `${target.repo} · ${target.kind.toUpperCase()} #${target.number} · ${target.title}` }),
      jsx('div', { className: 'text-muted-foreground break-all', children: `${target.url} · ${target.checkout}` }),
      target.state === 'merged' ? jsx(Button, { disabled: busy, onClick: () => void action('cleanup-preview'), children: 'Preview local cleanup' })
      : jsxs('div', { className: 'flex flex-wrap gap-2', children: [
        jsx(Button, { disabled: busy || latest.isPending || latest.isError, onClick: () => void action('dry-run'), children: 'Dry Run' }),
        jsx(Button, { disabled: busy || latest.isPending || latest.isError || target.kind !== 'pr', onClick: () => void action('review'), children: 'Review PR (read-only)' })
      ] }),
      target.kind === 'issue' && jsx('p', { className: 'text-muted-foreground', children: 'Write-enabled issue development is not enabled.' })
    ] }),
    cleanup?.state === 'already-clean' && jsx('p', { role: 'status', children: 'No matching local topic branch, worktree, or remote-tracking ref remains. Nothing was changed.' }),
    cleanup?.state === 'ready' && jsxs('section', { className: 'space-y-2 break-words', children: [
      jsx('h2', { className: 'font-semibold', children: 'Local cleanup preview' }),
      jsx('p', { children: `Switch ${cleanup.checkout} to main and fast-forward from ${cleanup.main_before} to ${cleanup.remote_main}.` }),
      cleanup.remove_worktree && jsx('p', { children: `Remove worktree: ${cleanup.worktree}` }),
      cleanup.remove_branch && jsx('p', { children: `Delete local branch: ${cleanup.branch}` }),
      cleanup.remove_tracking_ref && jsx('p', { children: `Delete stale local tracking ref: origin/${cleanup.branch}` }),
      jsx('p', { children: 'No GitHub writes. The launcher rechecks this plan before making changes.' }),
      jsx(Button, { variant: 'destructive', disabled: busy || !cleanup.token, onClick: () => void action('cleanup-apply'), children: 'Confirm local cleanup' }),
    ] }),
    pending && jsx('p', { role: 'status', children: 'Working…' }),
    run?.state === 'running' && jsx('p', { role: 'status', className: 'break-words', children: `${run.mode} running for ${run.requested_target}. You can keep chatting or close this panel.` }),
    error && jsx('p', { role: 'alert', children: error }),
    latest.isError && jsxs('div', { role: 'alert', children: [
      jsx('p', { children: 'Could not read the latest SDLC run.' }),
      jsx(Button, { onClick: () => void latest.refetch(), children: 'Retry status' })
    ] }),
    run?.state === 'failed' && jsx('p', { role: 'alert', children: `Latest run failed: ${run.error}` }),
    run?.state === 'finished' && run.mode === 'cleanup-only' && jsxs('section', { className: 'space-y-2 break-words', children: [
      jsx('h2', { className: 'font-semibold', children: `Local cleanup complete · ${run.repo} #${run.number}` }),
      jsx('p', { children: `main: ${run.main_after}` }),
      jsx('ul', { className: 'list-disc pl-5', children: run.completed?.map(item => jsx('li', { children: item }, item)) }),
    ] }),
    run?.state === 'finished' && run.mode !== 'cleanup-only' && jsxs('section', { className: 'space-y-2', children: [
      jsx('h2', { className: 'font-semibold', children: 'Latest result' }),
      jsx('p', { className: 'font-medium break-words', children: `${run.repo} #${run.number} · ${run.mode} · ${run.model}` }),
      jsx('p', { className: 'text-muted-foreground break-all', children: `Session: ${run.session_id}` }),
      run.head_sha && jsx('p', { className: 'break-all', children: `Reviewed head: ${run.head_sha}` }),
      jsx('pre', { className: 'whitespace-pre-wrap break-words font-sans', children: run.summary })
    ] })
  ] })
}

export default {
  id: 'sdlc-launcher', name: 'SDLC Launcher',
  register(ctx) {
    const request = (path, options) => ctx.rest(path, options)
    const render = () => jsx(RunnerSurface, { request })
    let closePane = null
    function openRunner() {
      if (typeof host.openWorkspace !== 'function') { host.navigate(route); return }
      if (closePane) { host.revealPane(paneId); return }
      closePane = host.openWorkspace(paneKey, {
        title: 'SDLC Runner', surface: 'tool-panel', minWidth: '20rem', render,
        onClose: () => { closePane = null },
      })
    }
    ctx.onDispose(() => closePane?.())
    ctx.register({ id: 'launcher-page', area: ROUTES_AREA, data: { path: route },
      render })
    ctx.register({ id: 'launcher-sidebar', area: SIDEBAR_PROFILE_GROUP_HEADER_AREA, data: {
      render: ({ profile }) => profile === 'sdlc'
        ? jsx(Button, { type: 'button', variant: 'ghost', onClick: openRunner, children: 'SDLC Runner' }) : null,
    } })
    ctx.register({ id: 'launcher-command', area: PALETTE_AREA,
      data: { id: 'sdlc-launcher.open', label: 'Start SDLC Run', keywords: ['trader', 'strategies', 'review'],
        run: openRunner } })
  }
}