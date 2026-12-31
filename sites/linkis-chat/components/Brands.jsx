'use client'

import { BRANDS } from '@/lib/models'
import { usePictures } from '@/lib/pictures'
import { session } from '@/lib/session'
import Icon from './Icons'
import Menu from './Menu'

// The large models on the network. One that is here opens to what it does.
export default function Brands() {
  const { market } = session.use()
  const online = market?.serving?.chat > 0
  const light = <i className={`dot ${online ? 'is-on' : ''}`} />
  return (
    <Menu label="Models on the network" className="service" button={<>{light}{BRANDS.find(({ on }) => on).name}<Icon name="low" size={15} /></>}>
      <p className="menu__title">Models</p>
      {BRANDS.map(({ name, maker, on }) => on ? (
        <details key={name} className="brand-row">
          <summary className="menu__item">
            {light}
            <span><b>{name}</b><small>{maker}{market && !online && ' · No provider online'}</small></span>
            <Icon name="low" size={16} />
          </summary>
          <Services />
        </details>
      ) : (
        <div key={name} className="menu__item is-off">
          <i className="dot" />
          <span><b>{name}</b><small>{maker}</small></span>
          <em className="tag">Coming soon</em>
        </div>
      ))}
    </Menu>
  )
}

const SERVICES = [['chat', 'Chat'], ['image', 'Image'], ['video', 'Video']]

function Services() {
  const { market, provider } = session.use()
  const pictures = usePictures()
  const { chat = 0, image = 0, video = 0 } = market?.serving ?? {}, line = market?.waiting?.chat ?? 0
  const serving = {
    chat: chat > 0 && `${chat > 1 ? `Each question goes to one of ${provider} at random` : `Answered by ${provider}`} · ${line ? `${line} in line` : 'no waiting'}`,
    image: pictures?.on ? `Pictures from a description · ${pictures.times}× bandwidth` : image > 0 && 'Pictures from a description',
    video: video > 0 && 'Short clips from a description',
  }
  return SERVICES.map(([id, name]) => (
    <div key={id} className={`menu__item ${serving[id] ? '' : 'is-off'}`}>
      <i className={`dot ${serving[id] ? 'is-on' : ''}`} />
      <span><b>{name}</b><small>{serving[id] || 'No provider yet'}</small></span>
    </div>
  ))
}
