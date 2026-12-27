import { answered, approvalCards } from './approval.js'
import { api, toast } from './lib.js'
import { app, canEdit } from './state.js'

async function answer(one, approve) {
  try {
    const { missing } = await api('api/ba-dashboard/v1/approvals', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ server: one.server, id: one.id, approve }) })
    toast(answered(one.title, approve, missing))
  } catch (e) {
    toast(e.message)
  }
  app.refresh()
}

// approvals shows the runs of ba-action that wait for someone, above the alerts.
export const approvals = () => approvalCards({ ...app.data.actions, canApprove: canEdit(), user: app.user, answer })
