'use client'

import { useId, useRef } from 'react'

// A button with a list of actions
export default function Menu({ label, className = 'icon-btn', button, children }) {
  const id = useId()
  const opener = useRef(null)
  const list = useRef(null)
  function place(event) {
    if (event.newState !== 'open') return
    const at = opener.current.getBoundingClientRect(), { offsetWidth: width, offsetHeight: height } = list.current
    const below = at.bottom + 6 + height < innerHeight - 8
    Object.assign(list.current.style, {
      left: `${Math.min(Math.max(8, at.left), innerWidth - width - 8)}px`,
      top: `${below ? at.bottom + 6 : Math.max(8, at.top - 6 - height)}px`,
    })
  }
  return (
    <>
      <button ref={opener} type="button" className={className} popoverTarget={id} aria-label={label} title={label}>{button}</button>
      <div ref={list} id={id} popover="auto" className="menu" onToggle={place} onClick={event => event.target.closest('button,a') && list.current.hidePopover()}>
        {children}
      </div>
    </>
  )
}
