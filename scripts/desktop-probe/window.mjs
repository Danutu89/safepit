// Runs in the sandbox: asks for a URL from inside VS Code's window, which has a
// trust store of its own. Usage: node window.mjs DEBUG_PORT URL
const [port, url] = process.argv.slice(2);
const pages = await (await fetch(`http://127.0.0.1:${port}/json`)).json();
const page = pages.find((p) => p.type === 'page' && p.url.includes('workbench'));
if (!page) throw new Error('no window yet');
const ws = new WebSocket(page.webSocketDebuggerUrl);
await new Promise((ok, fail) => { ws.onopen = ok; ws.onerror = fail; });
const expression = `fetch(${JSON.stringify(url)}, {mode: 'no-cors'}).then(() => 'answered', (e) => 'failed: ' + e)`;
ws.send(JSON.stringify({ id: 1, method: 'Runtime.evaluate', params: { expression, awaitPromise: true, returnByValue: true } }));
const answer = await new Promise((ok) => { ws.onmessage = (m) => ok(JSON.parse(m.data)); });
console.log(answer.result?.result?.value ?? JSON.stringify(answer));
ws.close();
