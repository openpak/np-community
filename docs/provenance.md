> Architecture correction, 2026-10-15: historical HLE/RPCN bridge, private
> user lookup, ticket export and bridge login work recorded below has been
> removed from active sources. Native real-console service parity is required.

# PS3 sign-in and social wire provenance

Sources are observed console traffic and clean-room protocol notes. No third-party
server implementation or vendor source code was used.

- `/nav/auth`, request fields and headers: observed from console traffic, 2026-10-15.
  Error reason `14` follows the wrong-password convention.
- Ticket version 4.0 and four-byte header: container `3000` (account data),
  container `3010` (entitlements), followed by the `3012` extension.
- Ticket times are Unix milliseconds.
- Native account ID is the adapter SHA-256 derivation from core account ID.
- The final `3012` extension is an **OpenPak addition**, signed with an
  owner-local Ed25519 key, binding the envelope and JSON claims.
- `/basic_view/sec/get_self_profile`, `/basic_update/sec/update_ptl` and
  `/basic_update/sec/update_ci`: XML replies with `result="00"` and required
  profile fields; empty optional fields stay present.
- TLS port 5223: `I5R-TICKET-AUTH` SASL stream, resource bind/session, standard
  roster query with group count, and `http://playstation.net/np/rt/profile`
  presence extension.
- Core `Social` and `Sessions` protos define canonical relationships, blocks,
  live leases and cross-platform presence. Every active OpenPak user is
  provisioned an `np` link.

## Idle stream and avatars (2026-10-15)

The adapter sends a whitespace heartbeat every 20 seconds to keep idle streams
alive past the console's 40-second send window.

Public `/basic_view/func/get_profile` returns only public name/country/avatar
data with a capability-authenticated URL (under 127 bytes).

## Trophy discovery and native reads/sync (2026-10-15)

- Resource XML discovery replies carry a 65-byte `<!--Sce-Np-Signature: ...-->`
  HMAC-SHA1 header over the XML padded to a 64-byte boundary, keyed by an
  operator-supplied compatibility key file (`NP_TROPHY_RESOURCE_KEY`).
- Trophy endpoints: `/trophy/sec/sync_trophies`,
  `/trophy/sec/get_multi_user_info_privacy`, `/trophy/sec/get_title_list_privacy`.
- PS3 point/level scale documented publicly at https://www.psdevwiki.com/ps3/Trophy.

## Native CAM account-management projection (2026-10-15)

`/native/cam/authenticate.action` returns identity (`0x5e`), settings (`0x5f`),
and service list (`0x16`) elements with zeroed defaults for unimplemented billing
fields.

## Native Matching2 discovery (2026-10-15)

`GET /np/resource/title/<communication-id>/matching/<communication-id>-matching.xml`
returns a signed `<matching2 status="alive|maintenance" titleid="..."/>` resource.
