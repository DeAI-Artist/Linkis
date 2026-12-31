'use client'

import { choose, modelList, useChosen } from '@/lib/models'
import { session } from '@/lib/session'
import Icon from './Icons'
import Menu from './Menu'
import SiteLink from './SiteLink'

const count = number => number.toLocaleString('en')
const clock = at => new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
const allowed = ({ each, limit, left }) => limit === undefined ? `${each} a day for every 10 LINKIS staked` : `${count(left)} of ${count(limit)} left today`

// Picks the model for the next question
export default function Models() {
  const list = modelList(session.use())
  const now = useChosen()
  if (!now) return null
  const locked = list.flatMap(({ models }) => models).find(one => one.locked)
  return (
    <Menu label="Choose a model" className="model" button={<>{now.recommended || now.id.startsWith('catgpt') ? now.name : `GPT-6 ${now.name}`}<Icon name="low" size={15} /></>}>
      {list.map(({ family, models }) => (
        <div key={family} role="group" aria-label={family} className="models">
          <p className="menu__title">{family}</p>
          {models.map(({ id, name, what, times, on, stake, quota, locked, recommended }) => (
            <button key={id} type="button" role="menuitemradio" aria-checked={id === now.id} disabled={!on || locked} onClick={() => choose(id)}>
              <span className="models__mark">{id === now.id && <Icon name="check" size={16} />}</span>
              <span className="models__what"><b>{name}{recommended && <em className="tag">Recommended</em>}</b><small>{!on ? 'Not available right now' : <>{what}{stake > 0 && <span className="models__stake">Needs {count(stake)} LINKIS staked</span>}{quota && <span className="models__stake">{allowed(quota)}</span>}</>}</small></span>
              <span className={`models__times ${times >= 10 ? 'is-high' : ''}`}>about {times} point{times === 1 ? '' : 's'}</span>
            </button>
          ))}
        </div>
      ))}
      <p className="models__note">Points are counted by tokens, so long questions, long chats and long answers take more. When the network is busy, that puts your next questions further back in line.{locked && (locked.quota?.left === 0
        ? <> {locked.name} is used up for today and is back at {clock(locked.quota.resetsAt)}. <SiteLink>Every 10 LINKIS more staked</SiteLink> give {locked.quota.each} more a day.</>
        : <> To use {locked.name}, <SiteLink>stake {count(locked.stake)} LINKIS in total</SiteLink>.</>)}</p>
    </Menu>
  )
}
