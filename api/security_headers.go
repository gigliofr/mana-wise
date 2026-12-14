package api

import "github.com/gigliofr/gokit/mw"

// contentSecurityPolicy vale per la SPA e per le risposte dell'API.
// Il frontend carica i font da Google Fonts, le immagini delle carte e i
// simboli di mana da Scryfall e interroga direttamente api.scryfall.com
// (anteprime e ricerca nell'editor).
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' https://fonts.googleapis.com; " +
	"font-src 'self' data: https://fonts.gstatic.com; " +
	"img-src 'self' data: blob: https://cards.scryfall.io https://svgs.scryfall.io; " +
	"connect-src 'self' https://api.scryfall.com; " +
	"manifest-src 'self'; " +
	"worker-src 'self'; " +
	"frame-ancestors 'self'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"object-src 'none'"

const permissionsPolicy = "camera=(), microphone=(), geolocation=(), payment=(), usb=()"

// securityHeaders imposta CSP, X-Frame-Options, Referrer-Policy e
// Permissions-Policy (più nosniff, da gokit). Il PDF della condivisione
// pubblica toglie la CSP: Chrome non apre il visualizzatore con object-src 'none'.
var securityHeaders = mw.SecurityHeaders(mw.SecurityOptions{
	FrameOptions:          "SAMEORIGIN",
	ReferrerPolicy:        "strict-origin-when-cross-origin",
	ContentSecurityPolicy: contentSecurityPolicy,
	PermissionsPolicy:     permissionsPolicy,
})
