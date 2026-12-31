import { Poppins } from 'next/font/google'
import './globals.css'

const poppins = Poppins({ subsets: ['latin'], weight: ['400', '500', '600'], variable: '--font', display: 'swap' })

const description = 'Chat with GPT on the Linkis network. One password, no email, no wallet.'

export const metadata = {
  metadataBase: new URL('https://www.linkis.chat'),
  title: 'linkis.chat',
  description,
  openGraph: { title: 'linkis.chat', description, url: 'https://www.linkis.chat', siteName: 'linkis.chat', type: 'website' },
}

export const viewport = { themeColor: '#0a0b0f', colorScheme: 'dark', interactiveWidget: 'resizes-content' }

export default function Layout({ children }) {
  return (
    <html lang="en" className={poppins.variable}>
      <body>{children}</body>
    </html>
  )
}
