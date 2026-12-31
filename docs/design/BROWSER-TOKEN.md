# A token for a browser

🟡 **Built** (M7 of [SCALE.md](SCALE.md)), and not used by a service yet. How to use it: [ADMIN-API.md](../ADMIN-API.md#browser-tokens).

The service in front of Safepit has the people and the screens; its workspaces are in several regions. A terminal or a file that a person opens there passes through that service today: browser, service, gateway, node. With this the browser goes to the gateway of the region by itself, with a token that the service asked for.

```mermaid
sequenceDiagram
    participant B as Browser
    participant A as Service
    participant G as Gateway of the region
    B->>A: open a terminal in sb1
    A->>A: may this person?
    A->>G: POST /admin/v1/owners/ws_7f3k/browser-tokens
    G-->>A: token, url
    A-->>B: token, url
    B->>G: WebSocket, with the token and the origin of the page
    Note over G: uses the token up, then opens the terminal
    A->>G: DELETE …/people/user_19/browser-tokens
    G-->>B: closes the terminal
```

## What a token is

`spb_eu_<48 hex digits>`, or `spb_<48 hex digits>` without `--region`: 192 random bits, with the region in the same place as in an [API key](../CONFIGURATION.md#regions), and the same `401 wrong_region` from another one. It says nothing else. What it opens is a row in the database, under the hash of the token:

| Of the row | |
| --- | --- |
| owner, sandbox | The one sandbox |
| action, path | `terminal`, or `read_file` or `write_file` with the path of the one file |
| person | An id that the service picks, opaque to Safepit. By the rules of an owner id, so that it fits in the path that takes the token back |
| admin token | The one it was made with. When that is revoked, so is this |
| used, expires | Good for 30 seconds, once |

**Why a row and not a signature.** A signed token needs no database, but "only once" and "not any more" do: with several gateways both are a question about what another one did. As there has to be a row, the signature would add nothing but a key to keep.

**Once** is one statement, `UPDATE … SET used_at = now WHERE hash = … AND used_at IS NULL AND expires_at > now`. Of two gateways that get the token at the same moment, one changes the row. The token is used up when it is shown, before it is compared with what was asked for: one that comes for another sandbox, action or path opens nothing and is spent.

## Where the token travels

**Never in a URL.** URLs end up in logs of proxies, in the history of the browser and in `Referer`. It isn't needed there:

- A page can't give a WebSocket headers, but it can name subprotocols: `new WebSocket(url, ["safepit.terminal", token])`. The gateway answers with `safepit.terminal`, never with the token.
- A file is a `fetch` with `Authorization: Bearer spb_…`. That costs a preflight. Files are at most 64 MiB, so a page can keep one as a `Blob` for a download.

The gateway takes the header off before a node or a sandbox sees the request, keeps only the hash, and logs neither. Should a proxy log all headers all the same, what it has is used up, or is for 30 seconds.

## Who may use it

**The page.** `--browser-origins https://app.example.com` lists the origins, compared exactly, without wildcards. Without the flag there are no such tokens. A request without `Origin`, or from another one, gets `403` before its token is looked at. A WebSocket has no CORS, so for terminals this check is all there is; for files the gateway also answers with the CORS headers, for that one origin and without credentials. A program that isn't a browser can write any `Origin`: against that there are the 192 bits and the 30 seconds, not this.

**The person.** The gateway knows no people and asks nobody. The service names one when it asks for the token, and later says that the same id is out:

```http
DELETE /admin/v1/owners/ws_7f3k/people/user_19/browser-tokens
```

That deletes the rows of the person for this owner, used or not. The row is also what an open terminal lives by: each gateway looks every 2 seconds whether the rows of what is open on it are still there, in one query, and closes what has none. No gateway has to reach another for that, and one that missed a message can't keep a terminal open. It is how a [suspension](../ADMIN-API.md#suspension) cuts connections. A database that doesn't answer closes nothing, as with tunnels: a revocation that couldn't be written is an error for the service, which asks again.

The service has to **check the person after it has the token** and before it gives it to the browser. Otherwise a token asked for just before the removal could arrive just after it.

Beside that a terminal ends as others do: with its sandbox, the suspension of the owner, or the admin token. The row goes when the terminal closes. A gateway that crashed can't delete it, so a row lives for 7 days at most, and a terminal of a browser with it.

## What a sandbox can do to the page

The answer with a file comes from the guest agent, and the code in the sandbox may have replaced that. API clients don't care for `Set-Cookie`, a redirect or `Access-Control-Allow-Origin`; a browser does, on the origin of the gateway. So only `Content-Type`, `Content-Length` and `Content-Range` get through, with `nosniff` and `no-store`.

## What it doesn't do

- **Lists of files, deleting, uploads in pieces.** They still go through the service.
- **Limits of its own.** Requests at the same moment count for the owner, as others do. How many tokens a person gets is up to the service.
- **Reasons.** A page doesn't see why a WebSocket was refused, only that it was. The service can ask for the state of the sandbox.
