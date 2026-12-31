'use client'

import { useEffect, useRef, useState } from 'react'
import { about, clock, progress } from '@/lib/progress'

export function useNow(every = 250) {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), every)
    return () => clearInterval(timer)
  }, [every])
  return now
}

// The bar, the time that has passed and the time that is left
export default function Progress({ steps, index, since, started, label }) {
  const now = useNow()
  const furthest = useRef(0)
  const { fraction, left, late } = progress(steps, index, Math.max(0, now - since))
  furthest.current = Math.max(furthest.current, fraction)
  const percent = Math.round(furthest.current * 100)
  const done = index >= steps.length
  return (
    <div className="progress">
      <div className="progress__bar" role="progressbar" aria-label={label} aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent}>
        <span style={{ transform: `scaleX(${furthest.current})` }} />
      </div>
      <div className="progress__time">
        <span>{done ? 'Done' : late ? 'Taking a little longer than usual' : left > 0 ? `${about(left)} left` : 'Any moment now'}</span>
        <span>{clock(Math.max(0, now - started))}</span>
      </div>
    </div>
  )
}
