'use client'

import { useId, useRef } from 'react'

// A "?" that opens a short explanation in plain words
export default function Help({ label, children }) {
  const id = useId()
  const button = useRef(null)
  const box = useRef(null)

  function place(event) {
    if (event.newState !== 'open') return
    const at = button.current.getBoundingClientRect(), { offsetWidth: width, offsetHeight: height } = box.current
    const left = Math.min(Math.max(12, at.left + at.width / 2 - width / 2), innerWidth - width - 12)
    const below = at.bottom + 8 + height < innerHeight - 12
    Object.assign(box.current.style, { left: `${left}px`, top: `${below ? at.bottom + 8 : Math.max(12, at.top - 8 - height)}px` })
  }

  return (
    <>
      <button ref={button} type="button" className="help" popoverTarget={id} aria-label={`What does this mean? ${label}`}>?</button>
      <div ref={box} id={id} popover="auto" className="help-box" onToggle={place}>
        <strong>{label}</strong>
        {children}
      </div>
    </>
  )
}
