// Progress through steps that each usually take a known time.
// steps: [{ ms }], index: the step now, spent: how long it has run.
// A step that takes longer than usual slows down near its end and never claims to be done.
export function progress(steps, index, spent) {
  const total = steps.reduce((sum, step) => sum + step.ms, 0)
  if (index >= steps.length) return { fraction: 1, left: 0, late: false }
  const before = steps.slice(0, index).reduce((sum, step) => sum + step.ms, 0)
  const after = steps.slice(index + 1).reduce((sum, step) => sum + step.ms, 0)
  const x = spent / steps[index].ms
  const eased = x < 0.85 ? x : 1 - 0.15 * Math.exp(-(x - 0.85) / 0.15)
  return { fraction: (before + steps[index].ms * Math.min(eased, 0.99)) / total, left: after + Math.max(0, steps[index].ms - spent), late: x > 1.4 }
}

// "about 40 s", "about 3 min"
export function about(ms) {
  const seconds = Math.ceil(ms / 1000)
  if (seconds > 90) return `about ${Math.round(seconds / 60)} min`
  return `about ${seconds > 10 ? Math.ceil(seconds / 5) * 5 : Math.max(seconds, 1)} s`
}

export const clock = ms => `${Math.floor(ms / 60000)}:${String(Math.floor(ms / 1000) % 60).padStart(2, '0')}`
