import { useEffect, useState } from 'react'
import PageBoundary from './components/PageBoundary'
import { api } from './api'
import NewRunPage from './pages/NewRunPage'
import RunPage from './pages/RunPage'
import SkillsPage from './pages/SkillsPage'
import EasyWorkflowPage from './pages/EasyWorkflowPage'
import WorkflowBuilderPage from './pages/WorkflowBuilderPage'
import SystemPage from './pages/SystemPage'
import ModulesPage from './pages/ModulesPage'
import WaitingPage from './pages/WaitingPage'
import ProjectsPage from './pages/ProjectsPage'
import ProjectPage from './pages/ProjectPage'
import WorkflowPage from './pages/WorkflowPage'
import WorkersPage from './pages/WorkersPage'
import TemplatesPage from './pages/TemplatesPage'
import Identity, { ChangePasswordCard } from './components/Identity'
import UsersPage from './pages/UsersPage'
import RolesPage from './pages/RolesPage'
import WaitingOnYou from './components/WaitingOnYou'
import Icon, { type IconName } from './components/Icon'

// tiny hash router. The app is one drill-down — projects → a project → a
// workflow → a run — and the addresses read the same way:
//   #/projects · #/projects/:p · #/projects/:p/+new
//   #/projects/:p/:w · #/projects/:p/:w/edit · #/projects/:p/:w/run
//   #/projects/:p/:w/runs/:id
//   #/waiting · #/modules[/:name] · #/system (settings: templates, skills, workers, users, roles)
// There is no top-level builder and no flat list of every run or every
// workflow: a workflow is made, edited and run from inside its project. The
// older addresses (#/runs/:id, #/workflows/:name/edit|new, #/workflows/new)
// still resolve, so a link somebody saved keeps working.
function useRoute() {
  const [h, setH] = useState(location.hash || '#/projects')
  useEffect(() => { const f = () => setH(location.hash || '#/projects'); addEventListener('hashchange', f); return () => removeEventListener('hashchange', f) }, [])
  return h.replace(/^#/, '').split('/').filter(Boolean)
}

export default function App() {
  const r = useRoute()
  // What this server actually runs on, asked once. It used to be hardcoded as
  // "postgres · s3", which stopped being true when sqlite and folder artifacts
  // arrived — a header that states the backend has to read it, not assume it.
  const [backend, setBackend] = useState('')
  useEffect(() => { api.doctor().then(d => setBackend(`${d.storage.driver} · ${d.storage.artifacts}`)).catch(() => setBackend('')) }, [])
  // Users and Roles are pages only where sign-in exists (ADR 0025): on the
  // loopback solo install auth is absent, and so are they.
  const [authRequired, setAuthRequired] = useState(false)
  useEffect(() => { api.whoami().then(w => setAuthRequired(!!w.authRequired)).catch(() => {}) }, [])
  const d = (x: string) => decodeURIComponent(x)
  let page = <ProjectsPage />
  if (r[0] === 'projects' && r[1]) {
    const p = d(r[1])
    if (r[2] === '+new') page = <WorkflowBuilderPage project={p} />
    else if (r[2] === '+easy') page = <EasyWorkflowPage project={p} />
    else if (r[2] === '+template') page = <TemplatesPage project={p} />
    else if (r[2] && r[3] === 'edit') page = <WorkflowBuilderPage project={p} name={d(r[2])} />
    else if (r[2] && r[3] === 'run') page = <NewRunPage project={p} name={d(r[2])} />
    else if (r[2] && r[3] === 'runs' && r[4]) page = <RunPage key={r[4]} id={r[4]} />
    else if (r[2]) page = <WorkflowPage project={p} name={d(r[2])} />
    else page = <ProjectPage name={p} />
  }
  else if (r[0] === 'runs' && r[1]) page = <RunPage key={r[1]} id={r[1]} />
  else if (r[0] === 'workflows' && r[1] === 'new' && !r[2]) page = <WorkflowBuilderPage project="local" />
  else if (r[0] === 'workflows' && r[1] && r[2] === 'edit') page = <WorkflowBuilderPage name={d(r[1])} />
  else if (r[0] === 'workflows' && r[1] && r[2] === 'new') page = <NewRunPage name={d(r[1])} />
  else if (r[0] === 'skills') page = <SkillsPage />
  else if (r[0] === 'modules') page = <ModulesPage key={r[1] || ''} name={r[1] ? d(r[1]) : undefined} />
  else if (r[0] === 'waiting') page = <WaitingPage />
  else if (r[0] === 'templates') page = <TemplatesPage />
  else if (r[0] === 'workers') page = <WorkersPage />
  else if (r[0] === 'system') page = <SystemPage authRequired={authRequired} />
  else if (r[0] === 'users') page = <UsersPage />
  else if (r[0] === 'roles') page = <RolesPage />
  else if (r[0] === 'password') page = <div><div className="subhead"><h1>Change password</h1></div><ChangePasswordCard /></div>
  const inProjects = !r[0] || ['projects', 'runs', 'workflows'].includes(r[0])
  // Four places. Everything else is reached from them: a workflow by drilling
  // down, templates/skills/workers/users from Settings.
  const inSettings = ['system', 'templates', 'skills', 'workers', 'users', 'roles', 'password'].includes(r[0])
  const nav: Array<[string, string, IconName, boolean]> = [
    ['Workflows', '#/projects', 'workflow', inProjects],
    ['Waiting on you', '#/waiting', 'warn', r[0] === 'waiting'],
    ['Modules', '#/modules', 'skills', r[0] === 'modules'],
    ['Settings', '#/system', 'system', inSettings],
  ]
  return (
    <div className="shell">
      {/* The few PLACES in the app, down the left. Everything inside a
          project is reached by drilling down, not from here. */}
      <aside className="side">
        <div className="brand">wf<span>nexus</span></div>
        <nav aria-label="Main">
          {nav.map(([label, to, icon, active]) => (
            <a key={to} href={to} className={active ? 'active' : ''}><Icon name={icon} /><span>{label}</span></a>))}
        </nav>
        <div className="foot">{backend ? `toolnexus · ${backend}` : 'toolnexus'}</div>
      </aside>
      <div className="main">
        <div className="top">
          <WaitingOnYou />
          <ThemeToggle />
          {/* Nothing at all on a loopback install with no users — see Identity. */}
          <Identity />
        </div>
        <div className="page"><PageBoundary resetKey={r.join("/")}>{page}</PageBoundary></div>
      </div>
    </div>
  )
}

/** Light / dark / follow the system. Remembered per browser; the tokens in
 *  index.css do the rest. */
function ThemeToggle() {
  const read = () => { try { return localStorage.getItem('wfx.theme') || '' } catch { return '' } }
  const [t, setT] = useState(read)
  useEffect(() => {
    if (t) document.documentElement.dataset.theme = t
    else delete document.documentElement.dataset.theme
    try { if (t) localStorage.setItem('wfx.theme', t); else localStorage.removeItem('wfx.theme') } catch { /* private mode */ }
  }, [t])
  const next = t === '' ? 'dark' : t === 'dark' ? 'light' : ''
  return <button className="theme" onClick={() => setT(next)} title="Theme">{t || 'auto'} theme</button>
}
