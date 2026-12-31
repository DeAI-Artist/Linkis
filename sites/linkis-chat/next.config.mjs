const dev = process.env.NODE_ENV === 'development'

// The page holds the visitor's key: only our own scripts run, and nobody may frame it.
// connect-src allows any https host because a provider may answer from its own address.
const policy = [
  "default-src 'self'",
  `script-src 'self' 'unsafe-inline'${dev ? " 'unsafe-eval'" : ''}`,
  "style-src 'self' 'unsafe-inline'",
  "img-src 'self' data: blob:",
  "font-src 'self' data:",
  `connect-src 'self' https:${dev ? ' ws:' : ''}`,
  "object-src 'none'",
  "base-uri 'self'",
  "form-action 'self'",
  "frame-ancestors 'none'",
].join('; ')

// The page that runs the scripts of answers, see public/lab/index.html. `sandbox` takes it out of this
// site: whatever a script does there, the visitor's key and chats are not within its reach.
const lab = [
  'sandbox allow-scripts',
  "default-src 'none'",
  "script-src 'unsafe-inline' 'unsafe-eval' blob: https://cdn.jsdelivr.net",
  'worker-src blob:',
  'connect-src https://cdn.jsdelivr.net https://pypi.org https://files.pythonhosted.org',
  "frame-ancestors 'self'",
].join('; ')

export default {
  poweredByHeader: false,
  devIndicators: false,
  headers: async () => [{
    source: '/:path*',
    headers: [
      { key: 'Content-Security-Policy', value: policy },
      { key: 'Referrer-Policy', value: 'no-referrer' },
      { key: 'X-Content-Type-Options', value: 'nosniff' },
      { key: 'Permissions-Policy', value: 'camera=(), microphone=(), geolocation=()' },
    ],
  }, {
    source: '/lab/:path*', headers: [{ key: 'Content-Security-Policy', value: lab }],
  }],
  // Links of the site before this one
  redirects: async () => [
    { source: '/chat/:id', destination: '/#:id', permanent: false },
    { source: '/login', destination: '/', permanent: false },
    { source: '/register', destination: '/', permanent: false },
  ],
}
