// The parts of a browser both threads of the page host use (host.mjs, worker.mjs): fetch and WebSocket as a document or
// Worker at an origin has them, over Node's own.
import {request} from "node:http";
import {Readable} from "node:stream";

const nodeFetch = globalThis.fetch;
const NodeWebSocket = globalThis.WebSocket;
// Response headers a cross-origin script reads without the server naming them (Fetch, CORS-safelisted).
const safelisted = new Set(["cache-control", "content-language", "content-length", "content-type", "expires", "last-modified", "pragma"]);

// fetch for a script at origin. Its own origin's files come from the web server at address by plain HTTP, as the load
// balancer in front of it asks for them. Every other origin must be one connect names, as the page's policy has it, and
// must allow this origin and name the headers the script may read (CORS). Refusals go to refused.
export function browserFetch({origin, address, connect, refused}) {
  return async (target, options = {}) => {
    const url = new URL(target, origin + "/v1/");
    if (url.origin === origin) return ownFile(url, address);
    if (!connect.includes(url.origin)) {
      refused("connect " + url.origin);
      throw new TypeError("Failed to fetch");
    }
    const {credentials, mode, cache, ...sent} = options;
    const headers = new Headers(options.headers);
    headers.set("Origin", origin);
    headers.set("Sec-Fetch-Mode", "cors");
    const response = await nodeFetch(url, {...sent, headers, ...(sent.body instanceof ReadableStream ? {duplex: "half"} : {})});
    const allowed = response.headers.get("Access-Control-Allow-Origin");
    if (allowed !== origin && allowed !== "*") {
      refused("cors " + url.origin + url.pathname);
      await response.body?.cancel();
      throw new TypeError("Failed to fetch");
    }
    const exposed = new Set((response.headers.get("Access-Control-Expose-Headers") ?? "").split(",").map((name) => name.trim().toLowerCase()));
    const visible = Array.from(response.headers).filter(([name]) => safelisted.has(name) || exposed.has(name));
    const bodiless = response.status === 204 || response.status === 205 || response.status === 304;
    return new Response(bodiless ? null : response.body, {status: response.status, statusText: response.statusText, headers: visible});
  };
}

function ownFile(url, address) {
  return new Promise((resolve, reject) => {
    const [hostname, port] = address.split(":");
    request({hostname, port, path: url.pathname + url.search, headers: {Host: url.host}}, (reply) => {
      const headers = Object.entries(reply.headers).map(([name, value]) => [name, String(value)]);
      resolve(new Response(Readable.toWeb(reply), {status: reply.statusCode, headers}));
    }).once("error", reject).end();
  });
}

// WebSocket for a script at origin, to the origins connect names.
export function browserWebSocket({origin, connect, refused}) {
  return class WebSocket extends NodeWebSocket {
    constructor(target, protocols = []) {
      const url = new URL(target);
      if (!connect.includes(url.origin)) {
        refused("connect " + url.origin);
        throw new DOMException("refused by the page's policy", "SecurityError");
      }
      super(url, {protocols, headers: {Origin: origin}});
    }
  };
}
