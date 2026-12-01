import type { Grant } from '@/api/client'

/** Minimum number of subject tokens for a never-expiring HTTP token (server: tokens.NeverExpiresMinTokens). */
export const neverExpiresMinTokens = 4

/**
 * Why these grants do not qualify for a never-expiring HTTP token, or null when they do. Mirrors the server's rule
 * (tokens.CheckNeverExpiresScope): at least one grant, and every grant either
 * - publish: no '>', at least 4 tokens, and the first three tokens literal with the first being "evt" ('*' only from
 *   the 4th token on), or
 * - state: a state name, or a pattern without '>' whose first token is literal (so '*' only from the 2nd token on),
 *   never starting with "pulse".
 */
export function neverExpiresProblem(grants: Grant[]): string | null {
  if (grants.length === 0) return 'Add at least one publish or state grant.'
  for (const g of grants) {
    const subject = g.subject ?? ''
    const toks = subject.split('.')
    if (g.action === 'state') {
      if (toks.includes('>')) return `State grant "${subject}" contains '>'; name the state or use '*' after a literal first token.`
      if (toks[0] === '*') return `State grant "${subject}" must start with a literal token.`
      if (toks[0] === 'pulse') return `State grant "${subject}" may not start with pulse.`
      continue
    }
    if (g.action !== 'publish') return 'Only publish and state grants qualify; remove the subscribe and request grants.'
    if (toks.includes('>')) return `"${subject}" ends in '>'; name the subject up to its 4th token or later.`
    if (toks.length < neverExpiresMinTokens) return `"${subject}" needs at least ${neverExpiresMinTokens} tokens (evt.<domain>.<entity>.<action>).`
    if (toks[0] !== 'evt' || toks[1] === '*' || toks[2] === '*') return `"${subject}" must start with literal evt.<domain>.<entity>; '*' is allowed only from the 4th token on.`
  }
  return null
}
