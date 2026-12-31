'use client'

import { useEffect, useRef, useState } from 'react'
import { load } from '@/lib/pictures'
import Icon from './Icons'

export default function Picture({ id, width, height, about }) {
  const [shown, setShown] = useState(null)
  const large = useRef(null)
  useEffect(() => {
    let here = true, url
    void load(id).then(blob => {
      if (!here) return
      url = blob && URL.createObjectURL(blob)
      setShown({ url, type: blob?.type.split('/')[1] })
    })
    return () => { here = false; if (url) URL.revokeObjectURL(url) }
  }, [id])
  if (shown && !shown.url) return <p className="muted">This picture is no longer kept in this browser.</p>
  const name = about.replace(/[^\p{L}\p{N}]+/gu, '-').replace(/^-|-$/g, '').slice(0, 40) || 'picture'
  return (
    <figure className="picture" style={{ aspectRatio: `${width} / ${height}`, width: `min(100%, 480px, ${Math.round(560 * width / height)}px)` }}>
      {shown && <>
        <button type="button" aria-label="Show it large" onClick={() => large.current.showModal()}><img src={shown.url} alt={about} /></button>
        <a className="icon-btn" href={shown.url} download={`linkis-${name}.${shown.type}`} aria-label="Download" title="Download"><Icon name="down" size={16} /></a>
        <dialog ref={large} className="large" aria-label={about} onClick={() => large.current.close()}><img src={shown.url} alt={about} /></dialog>
      </>}
    </figure>
  )
}
