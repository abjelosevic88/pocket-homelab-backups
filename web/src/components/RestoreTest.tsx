// The weekly restore test: Pocket Core's database and one other app's come
// out of the newest backup and are checked. Shown on the Restore page.
import { useState } from 'react'
import { Link } from 'react-router-dom'
import { api, V1 } from '../lib/api'
import { useApp } from '../lib/app-context'
import { cronText, fmtBytes, friendlyTime, until } from '../lib/format'
import { LiveProgress } from './cards'
import { ScheduleInput } from './editors/common'
import { Icon } from './icons'
import { Badge, StepIcon } from './Status'
import { Card, errMsg, Modal, SettingRow, Switch, useAsync, useToast } from './ui'

type Check = { name: string; status: 'ok' | 'warning' | 'failed' | 'skipped'; detail?: string }
type Result = {
  source_id: number; name: string; role: 'core' | 'app'; job_name?: string; repository?: string
  snapshot?: string; snapshot_time?: string; size: number; tables: number
  status: 'passed' | 'warning' | 'failed'; reason: string; checks: Check[]
}
type Drill = { id: number; run_id: number | null; trigger: string; status: string; started_at: string; finished_at: string; results: Result[]; error: string }
type Data = {
  settings: { enabled: boolean; schedule: string }
  recent: Drill[]; next_run?: string; next_app?: string; has_core: boolean; apps: number; running: boolean
}

const BADGE: Record<string, ['ok' | 'warn' | 'crit' | 'off' | 'run', string, string]> = {
  passed: ['ok', 'check-circle', 'Passed'],
  warning: ['warn', 'alert', 'Passed, with a note'],
  failed: ['crit', 'x-circle', 'Failed'],
  cancelled: ['off', 'stop', 'Stopped'],
  running: ['run', 'refresh', 'Running'],
}
const STEP: Record<string, 'ok' | 'warning' | 'failed'> = { passed: 'ok', warning: 'warning', failed: 'failed' }
const CHECK_ICON: Record<string, string> = { ok: 'check', skipped: 'minus', warning: 'alert', failed: 'x' }

function DrillBadge({ status }: { status: string }) {
  const [lvl, icon, label] = BADGE[status] || ['off', 'circle', status]
  return <Badge lvl={lvl} icon={icon}>{label}</Badge>
}

export function RestoreTest() {
  const { version, h12, bump } = useApp()
  const { toast } = useToast()
  const [editing, setEditing] = useState(false)
  const [starting, setStarting] = useState(false)
  const q = useAsync(() => api.get<Data>(`${V1}/restore-test`), [version])
  const d = q.data
  if (!d) return null
  const current = d.recent[0]
  const running = d.running || current?.status === 'running'
  const last = d.recent.find(x => x.status !== 'running')
  const earlier = d.recent.filter(x => x.status !== 'running' && x !== last).slice(0, 4)

  const start = async () => {
    setStarting(true)
    try { await api.post(`${V1}/restore-test/run`); toast('Restore test started'); bump() } catch (e) { toast(errMsg(e), 'err') } finally { setStarting(false) }
  }

  const when = d.settings.enabled ? `${cronText(d.settings.schedule)}${d.next_run ? ` · next ${until(d.next_run)}` : ''}` : 'The weekly test is off'
  return (
    <Card title={<span className="row"><Icon name="shield-check" size={16} />Restore test</span>}
      sub="Each week a backup is brought back and checked, so you know it works."
      actions={<>
        <button className="btn ghost sm" onClick={() => setEditing(true)}><Icon name="clock" size={13} />{d.settings.enabled ? 'When' : 'Off'}</button>
        <button className="btn sm" disabled={running || starting} onClick={start}><Icon name="play" size={13} />Run test now</button>
      </>}>
      <div className="stack tight">
        <div className="muted small">{when}{d.next_app ? ` · next app: ${d.next_app}` : ''}</div>
        {running && current?.run_id && <LiveProgress runId={current.run_id} />}
        {!last && !running && <div className="muted small">No test has run yet.</div>}
        {last && (
          <>
            <div className="row wrap">
              <DrillBadge status={last.status} />
              <span className="muted small">{friendlyTime(last.finished_at || last.started_at, h12)}</span>
              <span className="spacer" />
              {last.run_id && <Link to={`/runs/${last.run_id}`} className="small">Details</Link>}
            </div>
            {last.error && <div className="callout danger"><Icon name="x-circle" size={15} /><span>{last.error}</span></div>}
            <div className="drill-list">
              {last.results.map(r => (
                <div key={r.source_id + r.name} className="drill-row">
                  <StepIcon status={STEP[r.status] || 'failed'} />
                  <div className="grow min0">
                    <div className="row"><b className="ellipsis">{r.name}</b>{r.role === 'core' && <Badge lvl="info">every week</Badge>}</div>
                    <div className="small">{r.reason}</div>
                    {r.snapshot_time && <div className="muted xsmall">Backup of {friendlyTime(r.snapshot_time, h12)}{r.repository ? ` in ${r.repository}` : ''}{r.size ? ` · ${fmtBytes(r.size)}` : ''}</div>}
                    {r.checks.length > 0 && (
                      <div className="drill-checks">
                        {r.checks.map(c => (
                          <span key={c.name} className={`drill-check ${c.status}`} title={c.detail || undefined}>
                            <Icon name={CHECK_ICON[c.status] || 'circle'} size={11} strokeWidth={2.4} />{c.name}
                          </span>
                        ))}
                      </div>
                    )}
                  </div>
                </div>
              ))}
            </div>
          </>
        )}
        {earlier.length > 0 && (
          <div className="drill-earlier muted xsmall">
            <span>Earlier:</span>
            {earlier.map(x => (
              <Link key={x.id} to={x.run_id ? `/runs/${x.run_id}` : '/restore'} className="row" style={{ gap: 4 }}>
                <DrillBadge status={x.status} />
                <span>{friendlyTime(x.finished_at || x.started_at, h12)} · {x.results.map(r => r.name).join(', ')}</span>
              </Link>
            ))}
          </div>
        )}
      </div>
      {editing && <DrillSettings settings={d.settings} onClose={() => setEditing(false)} onSaved={() => { setEditing(false); bump() }} />}
    </Card>
  )
}

function DrillSettings({ settings, onClose, onSaved }: { settings: Data['settings']; onClose: () => void; onSaved: () => void }) {
  const { toast } = useToast()
  const [enabled, setEnabled] = useState(settings.enabled)
  const [schedule, setSchedule] = useState(settings.schedule)
  const [busy, setBusy] = useState(false)
  const save = async () => {
    setBusy(true)
    try { await api.put(`${V1}/restore-test`, schedule ? { enabled, schedule } : { enabled: false }); toast('Saved'); onSaved() } catch (e) { toast(errMsg(e), 'err') } finally { setBusy(false) }
  }
  return (
    <Modal title="Restore test" onClose={onClose} size="sm" footer={<>
      <button className="btn" onClick={onClose}>Cancel</button>
      <button className="btn primary" disabled={busy} onClick={save}>Save</button>
    </>}>
      <div className="stack">
        <SettingRow title="Test on its own" help="Pocket Core and one other app each time, in turn. You hear about it only if it fails.">
          <Switch checked={enabled} onChange={setEnabled} label="Test on its own" />
        </SettingRow>
        {enabled && <ScheduleInput value={schedule} onChange={setSchedule} manualLabel="Never" />}
      </div>
    </Modal>
  )
}
