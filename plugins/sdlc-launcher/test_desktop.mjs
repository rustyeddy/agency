import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { SourceTextModule, SyntheticModule, createContext } from 'node:vm'

const registrations = new Map()
const requests = []
let pane
let revealed
let latest = { state: 'idle' }
let latestOptions
let cleanupScenario = false
let state = []
let slot = 0
const jsx = (type, props) => ({ type, props })
const context = createContext({ setTimeout })
const exportsByModule = {
  '@hermes/plugin-sdk': { Button: 'button', Input: 'input', PALETTE_AREA: 'palette', ROUTES_AREA: 'routes',
    SIDEBAR_PROFILE_GROUP_HEADER_AREA: 'sidebar', useValue: value => value,
    useQuery: options => {
      latestOptions = options
      return { data: latest, refetch: async () => { latest = await options.queryFn() } }
    },
    host: { state: { focusedSessionProfile: 'sdlc', connectionId: null },
      openWorkspace: (key, options) => { pane = { key, options }; return () => options.onClose() },
      revealPane: id => { revealed = id } } },
  react: { useState: initial => {
    const index = slot++
    if (!(index in state)) state[index] = initial
    return [state[index], value => { state[index] = value }]
  } },
  'react/jsx-runtime': { jsx, jsxs: jsx }
}
const plugin = new SourceTextModule(await readFile(new URL('./desktop/plugin.js', import.meta.url), 'utf8'), { context })
await plugin.link(name => {
  const values = exportsByModule[name]
  assert.ok(values, name)
  return new SyntheticModule(Object.keys(values), function () {
    for (const [key, value] of Object.entries(values)) this.setExport(key, value)
  }, { context })
})
await plugin.evaluate()
const canonical = 'https://github.com/rustyeddy/strategies/pull/72'
plugin.namespace.default.register({
  register: entry => registrations.set(entry.area, entry),
  onDispose: () => {},
  rest: async (path, options) => {
    requests.push({ path, options })
    if (path === '/preview') return { kind: 'pr', state: cleanupScenario ? 'merged' : 'open', number: 72, repo: 'rustyeddy/strategies', url: canonical, checkout: '/src/strategies' }
    if (path === '/cleanup/preview') return { state: 'ready', token: 'test-token', checkout: '/src/strategies', remove_worktree: true, worktree: '/src/test-owned', remove_branch: true, branch: 'test/owned' }
    if (path === '/cleanup/apply') return { run_id: 'test-cleanup' }
    if (path === '/runs') return { run_id: 'test-run' }
    if (path === '/runs/latest') return { state: 'running', requested_target: canonical, mode: 'review' }
    throw new Error(path)
  }
})
const command = registrations.get('palette').data
assert.equal(command.label, 'Start SDLC Run')
const shortcut = registrations.get('sidebar').data.render({ profile: 'sdlc' })
assert.equal(shortcut.props.children, 'SDLC Runner')
assert.equal(registrations.get('sidebar').data.render({ profile: 'trader' }), null)
shortcut.props.onClick()
assert.equal(pane.options.surface, 'tool-panel')
command.run()
assert.equal(revealed, `plugin-workspace:${pane.key}`)
const render = () => {
  slot = 0
  const surface = pane.options.render()
  const runner = surface.type(surface.props)
  return runner.type(runner.props)
}
function all(node, type) {
  if (!node || typeof node !== 'object') return []
  const children = node.props?.children
  return [ ...(node.type === type ? [node] : []), ...(Array.isArray(children) ? children : [children]).flatMap(child => all(child, type)) ]
}
all(render(), 'input')[0].props.onChange({ target: { value: 'strategies 72' } })
all(render(), 'form')[0].props.onSubmit({ preventDefault() {} })
await new Promise(resolve => setImmediate(resolve))
const review = all(render(), 'button').find(button => button.props.children === 'Review PR (read-only)')
assert.ok(review && !review.props.disabled)
review.props.onClick()
await new Promise(resolve => setImmediate(resolve))
assert.equal(requests[0].options.body.target, 'strategies 72')
assert.equal(requests[1].options.body.target, canonical)
assert.equal(requests[1].options.body.mode, 'review')
assert.match(all(render(), 'p').find(p => p.props.role === 'status').props.children, /running/)
assert.equal(latestOptions.refetchInterval({ state: { data: latest } }), 2200)
pane.options.onClose()
state = []
latest = { state: 'finished', model: 'gpt-6.2-sol', mode: 'review', summary: 'Test review result' }
shortcut.props.onClick()
assert.equal(all(render(), 'pre')[0].props.children, 'Test review result')
assert.equal(requests.filter(request => request.path === '/runs').length, 1)
cleanupScenario = true
state = []
latest = { state: 'idle' }
all(render(), 'input')[0].props.onChange({ target: { value: 'strategies 72' } })
all(render(), 'form')[0].props.onSubmit({ preventDefault() {} })
await new Promise(resolve => setImmediate(resolve))
const button = label => all(render(), 'button').find(node => node.props.children === label)
assert.equal(button('Review PR (read-only)'), undefined)
assert.equal(button('Confirm local cleanup'), undefined)
button('Preview local cleanup').props.onClick()
await new Promise(resolve => setImmediate(resolve))
assert.equal(requests.filter(request => request.path === '/cleanup/apply').length, 0)
button('Confirm local cleanup').props.onClick()
await new Promise(resolve => setImmediate(resolve))
assert.equal(requests.find(request => request.path === '/cleanup/apply').options.body.token, 'test-token')
console.log('Sidebar, review reopening, and separate cleanup preview and confirmation passed (SDK harness).')
