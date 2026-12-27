# hebi8-Orbit · Active Focus & Priority Steering

Single-user personal Agent Development Environment (ADE) delivery and review workbench (`hebi8/orbit`), centered on logical `Project` workspaces, immutable deliveries / Git Checkpoints, inline code and artifact review loops, and standard upstream ACP adapters (`agy`, `claude-agent-acp`, `codex-acp`).

## `Now` — Local-First ADE UX & Capability (Primary Focus)

- **Zero-network-tax primary home**: Default setup co-locates `h8o-hub`, primary `h8o-runner`, `h8o-client`, and `h8o-busd` on the user's primary machine (`127.0.0.1` loopback).
- **No remote-parity compromise or legacy baggage**: Optimize directly for local human–ADE interaction ergonomics and capability. Ship local-first capabilities (direct local IDE handoff, OS native notifications, loopback gateways, responsive timeline/composer UX) without crippling local ergonomics for remote symmetry.
- **Pragmatic legacy cleanup**: When older LAN-first assumptions, error hints, or stale tests conflict with current Local-first contracts, update or remove the outdated expectation directly in touched modules instead of adding compatibility shims (avoid aimless repo-wide churn).

## `Keep` — Preserved Seams (Maintain, Do Not Over-Engineer)

- **`Project → Part → Location` & plain-folder execution**: Keep the 3-layer workspace abstraction and zero-shadow-Git folder execution intact so auxiliary LAN machines connect cleanly without extra ceremony.
- **Clean runtime & bus boundaries**: Keep standard ACP runner serialization/outbox (`h8o-runner`) decoupled from the standalone Session Bus (`busd/` `bus_say` / `bus_read` / `bus_news` / `bus_subscribe`, retaining `bus_schedule` only as a hidden execution alias).
- **Low-friction multi-machine extensions**: Auxiliary LAN machines act as outbound compute Runners; public VPS nodes act strictly as stateless relays or human-approved outbound SSH deploy targets; external triggers favor zero-config outbound polling (such as GitHub ETag polling).

## `Parked` — Frozen Design Reserves (`docs/parked/`)

- **Route X decentralized peer mesh**: Symmetric `orbitd` daemon merger, Ed25519 multi-writer signed oplogs, and duty-node mesh ([docs/parked/peer-mesh-and-v3-spec.md](docs/parked/peer-mesh-and-v3-spec.md)).
- **Heavy public inbound webhook infrastructure**: Generic public webhook ingress/tunneling beyond narrow HMAC hooks and outbound polling.
- **Heavy local model runtimes (e.g. local ASR / speech models)**: Must never be bundled or tightly coupled into Orbit core; expose at most an optional external plugin seam.

## How to Pivot & Precedence

To shift focus later, update `Now / Keep / Parked` here and move specs between `docs/active/` and `docs/parked/`.
**Conflict precedence**: `FOCUS.md` → root & domain `AGENTS.md` → `docs/active/` → `docs/parked/` (reference only) → `docs/archive/` (historical provenance only).
