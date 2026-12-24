# Worker types and client capabilities

## One Worker entity

A Worker is the execution environment, regardless of where it runs. Its stable `id` identifies the same Worker in the local desktop registry, Gateway, and Server device registry. `kind` describes the runtime transport (`cloud`, `desktop-container`, or `desktop-process`); `form` describes container persistence (`sandbox` or `computer`). Client-facing `workerType` describes its role:

| Worker type | Meaning |
| --- | --- |
| `cloud-sandbox` | Sandbox provisioned by the Server |
| `local-computer` | This desktop's default Worker, attached to the host computer |
| `personal-computer` | A registered computer reached through the Server |
| `local-sandbox` | An isolated sandbox created by this desktop |

The Worker ID remains stable when a desktop registers that Worker with the Server. The local computer's Web/mobile sharing switch is off by default; enabling it exposes that same Worker to the owner's Web and mobile clients. Ownership and sharing are access-control relationships, not a second Worker record. A computer shared by another person remains the owner's Worker ID and is exposed to recipients only after explicit sharing.

## Capabilities

| Client connection | Chat | Files | Terminal | Desktop |
| --- |:---:|:---:|:---:|:---:|
| Web/mobile → cloud sandbox | ✓ | ✓ | ✓ | ✓ |
| Web/mobile → registered personal computer with sharing enabled | ✓ | ✓ | ✓ | — |
| Desktop → local computer | ✓ | Host files | Host terminal | — |
| Desktop → cloud/local sandbox | ✓ | ✓ | ✓ | ✓ |
| Desktop → shared personal computer | ✓ | ✓ | ✓ | ✓ (Gateway stream pending) |

The UI derives actions from the client kind and `workerType`; it must not infer product capabilities directly from `kind` or `form`.

## Sharing

Sharing is explicit and owner-controlled. A share grants a recipient access to that Worker; revoking the share removes it from their device list and blocks future Worker RPCs. Power, rename, deletion, and share management remain owner-only. Sessions remain owned by the user who created them.

## Transport note

Worker RPC already supports chat, workspace files, and terminal requests over Gateway. Remote desktop uses an HTTP/WebSocket proxy. The Server currently has a direct provisioner proxy for cloud Workers; reaching a desktop behind NAT requires a Gateway HTTP/WebSocket stream before shared personal computers and remote local sandboxes can expose desktop. Until then, the UI exposes desktop only for cloud Workers and local sandboxes running inside the desktop client.
