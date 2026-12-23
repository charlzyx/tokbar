export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    const path = url.pathname;

    if (path === "/health") {
      return new Response(JSON.stringify({ ok: true, service: "tokbar" }), {
        headers: {
          "content-type": "application/json; charset=utf-8",
          "cache-control": "no-store",
        },
      });
    }

    if (path === "/api/update" || path === "/v1/latest.json") {
      const target = new URL("/api/update.json", url.origin);
      const res = await env.ASSETS.fetch(new Request(target, request));
      const headers = new Headers(res.headers);
      headers.set("content-type", "application/json; charset=utf-8");
      headers.set("access-control-allow-origin", "*");
      headers.set("cache-control", "public, max-age=60");
      return new Response(res.body, { status: res.status, headers });
    }

    if (path === "/download/dmg" || path === "/download/latest") {
      const manifestReq = new Request(new URL("/api/update.json", url.origin));
      const manifestRes = await env.ASSETS.fetch(manifestReq);
      if (manifestRes.ok) {
        const data = await manifestRes.json();
        const primaryUrl = data.dmgDownloadURL || data.downloadURL;
        const fallbackUrl = data.githubDmgURL || "";

        if (primaryUrl) {
          try {
            const parsed = new URL(primaryUrl);
            if (parsed.origin === url.origin && parsed.pathname.startsWith("/releases/")) {
              const probe = await env.ASSETS.fetch(
                new Request(new URL(parsed.pathname, url.origin), { method: "HEAD" })
              );
              if (probe.ok) {
                return Response.redirect(primaryUrl, 302);
              }
              if (fallbackUrl) {
                return Response.redirect(fallbackUrl, 302);
              }
            }
          } catch {
            // Fall through to direct redirect
          }
          return Response.redirect(primaryUrl, 302);
        }
        if (fallbackUrl) {
          return Response.redirect(fallbackUrl, 302);
        }
      }
      const repo = env.GITHUB_REPO || "charlzyx/tokbar";
      return Response.redirect(`https://github.com/${repo}/releases/latest`, 302);
    }

    const res = await env.ASSETS.fetch(request);

    if (path.startsWith("/releases/")) {
      const headers = new Headers(res.headers);
      headers.set("access-control-allow-origin", "*");
      headers.set("cache-control", "public, max-age=300");
      if (path.endsWith(".dmg")) {
        headers.set("content-type", "application/x-apple-diskimage");
        headers.set("content-disposition", "attachment");
      } else if (path.endsWith(".zip")) {
        headers.set("content-type", "application/zip");
        headers.set("content-disposition", "attachment");
      }
      return new Response(res.body, { status: res.status, headers });
    }

    return res;
  },
};
