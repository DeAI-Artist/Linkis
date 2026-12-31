'use client'

import { useSyncExternalStore } from 'react'

// A value outside React that components can follow.
export function createStore(initial) {
  let state = initial
  const followers = new Set()
  const subscribe = follower => {
    followers.add(follower)
    return () => followers.delete(follower)
  }
  return {
    get: () => state,
    set(patch) {
      state = { ...state, ...(typeof patch === 'function' ? patch(state) : patch) }
      for (const follower of [...followers]) follower()
    },
    subscribe,
    // pick has to return the same reference while nothing changed
    use: (pick = whole => whole) => useSyncExternalStore(subscribe, () => pick(state), () => pick(initial)),
  }
}
