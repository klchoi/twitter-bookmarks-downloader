// ==UserScript==
// @name         Twitter Bookmarks Sync to Local
// @namespace    http://tampermonkey.net/
// @version      0.4
// @description  Intercept XHR to sync bookmarks, with auto-scroll, unattended periodic sync, and gated-embed recovery.
// @author       Gemini
// @match        https://x.com/*
// @match        https://twitter.com/*
// @run-at       document-start
// @grant        unsafeWindow
// @grant        GM_xmlhttpRequest
// @connect      YOUR-TBD-HOST
// ==/UserScript==

;(function () {
  'use strict'
  // Set this to your tbd server's /api/sync-raw endpoint before installing.
  const RAW_SYNC_URL = 'https://YOUR-TBD-HOST/api/sync-raw'

  // How often an idle bookmarks tab reloads itself to pick up new bookmarks.
  const AUTO_RELOAD_MS = 30 * 60 * 1000
  // When the tab is in the foreground a reload would yank the page out from
  // under whoever is reading it, so retry after this instead.
  const AUTO_RETRY_MS = 5 * 60 * 1000
  // Consecutive failures at which a run gives up.
  const MAX_SYNC_FAILURES = 5
  // A POST that never completes counts as no failure at all, so a backend that
  // accepts the connection and then stalls would leave a scroll running with
  // nothing to bound it. The handler only touches the local database, media
  // downloads happening on a worker, so anything this slow is already broken.
  const SYNC_TIMEOUT_MS = 30 * 1000
  // x.com moved bookmarks from /i/bookmarks to /i/history in August 2026. The
  // old route is kept as well: the underlying GraphQL operation was not renamed
  // along with the route, which suggests a relabelling that could be reverted
  // or rolled out unevenly.
  const SYNC_PATHS = ['/i/bookmarks', '/i/history']

  const onSyncPage = () => SYNC_PATHS.some((p) => window.location.pathname.includes(p))

  console.log('[TBD v0.4] Terminal UI Edition loaded.')
  const SYNC_SOURCE_URL = RAW_SYNC_URL.replace(/\/sync-raw$/, '/sync-source')

  // Gated-embed recovery. These bookmarks embed another post's video but the
  // Bookmarks response carries no media for them; the source returned an
  // empty tombstone logged-out (likely age-gated, maybe alive logged-in).
  // [GATED] replays each source id through TweetResultByRestId in page
  // context (owner's session) and POSTs any media found to /api/sync-source,
  // which attaches it to the bookmark for the normal download worker.
  // Generated 2026-12-15 from /api/report-embeds + syndication check.
  const GATED = [
    { b: '2123173238595260466', s: '2089711029479739684' },
    { b: '2121208320845398501', s: '2121151078846844951' },
    { b: '2121030287056621941', s: '2121030287056621941' },
    { b: '2121060486779396288', s: '2121060486779396288' },
    { b: '2121000093683945482', s: '2121000093683945482' },
    { b: '2120094121490514328', s: '2120094121490514328' },
    { b: '2120079025653841952', s: '2120079025653841952' },
    { b: '2120161648313065896', s: '1949964208927306000' },
    { b: '2114133263606575332', s: '2109433869430645242' },
    { b: '2113399249270702500', s: '2112346491687719207' },
    { b: '2109731707201241271', s: '2109731707201241271' },
    { b: '2094616510404731312', s: '2093414985258983773' },
    { b: '2093439538651971640', s: '2091733293482090771' },
    { b: '2088342726677037320', s: '2085519476762595428' },
    { b: '2085825475096576372', s: '1949964208927306000' },
    { b: '2085607620283675129', s: '2075697664432193632' },
    { b: '2082539706211004838', s: '2055991747449405451' },
    { b: '2075343039694802952', s: '2070954648190472194' },
    { b: '2072030654402097607', s: '2069963271093051436' },
    { b: '2072088615073538505', s: '1820121770592178535' },
    { b: '2071657389745377778', s: '1820121770592178535' },
    { b: '2071836631716569229', s: '2058370370160222403' },
    { b: '2071644746825781523', s: '1949094544399806465' },
    { b: '2071566271758627293', s: '1949094544399806465' },
    { b: '2071490055374541233', s: '2071402772487176293' },
    { b: '2071020755010146321', s: '2071020755010146321' },
    { b: '2067120292745638285', s: '2066918203369148455' },
    { b: '2066486929856635344', s: '2064980705545695290' },
    { b: '2065680922809139554', s: '2063163482808185193' },
    { b: '2065481000524673303', s: '2065385683418599898' },
    { b: '2064970921975349733', s: '2058370370160222403' },
    { b: '2059674118857838905', s: '2050693114906419290' },
    { b: '2058150619232272783', s: '1991355254936596830' },
    { b: '2058112239207698633', s: '2024142324352090312' },
    { b: '2053450073963381179', s: '2053018382111494212' },
    { b: '2049128693407060172', s: '2022631655928713219' },
  ]

  // Last-seen GraphQL URLs by operation, so the recovery fetch reuses x.com's
  // own queryIds instead of hardcoding ones that will rot.
  const seenOps = new Map()
  // Request headers the page sent with those operations (bearer, csrf, client
  // hints). Replayed verbatim: without them the API answers 403.
  const seenHeaders = new Map()
  // POST bodies the page sent (some ops carry variables in the body, where a
  // URL edit never lands — replaying only the URL refetches the template's
  // own tweet forever). Replayed with the same id override as the URL.
  const seenBodies = new Map()

  const GatedRecovery = {
    running: false,

    stash(url, headers, body) {
      const op = url.split('?')[0].split('/').pop()
      if (op === 'TweetResultByRestId' || op === 'TweetDetail') {
        seenOps.set(op, url)
        if (headers) seenHeaders.set(op, { ...headers })
        if (typeof body === 'string' && body) seenBodies.set(op, body)
      }
    },

    setVars(obj, op, sourceId) {
      if (op === 'TweetResultByRestId') {
        obj.rest_id = sourceId
        delete obj.id
        delete obj.focalTweetId
      } else {
        obj.focalTweetId = sourceId
      }
      return obj
    },

    varsFor(op, url, sourceId) {
      const u = new URL(url)
      const v = JSON.parse(u.searchParams.get('variables') || '{}')
      u.searchParams.set('variables', JSON.stringify(this.setVars(v, op, sourceId)))
      return u.toString()
    },

    async fetchSource(op, url, sourceId) {
      const headers = seenHeaders.get(op) || {}
      const bodyTpl = seenBodies.get(op)
      if (bodyTpl) {
        // The page POSTs variables in the body: a URL-only edit is ignored
        // server-side and every fetch returns the template's own tweet.
        // Keep the full template URL (features/fieldToggles are required)
        // and refresh variables in both URL and body.
        let body
        try {
          body = JSON.stringify(this.setVars(JSON.parse(bodyTpl), op, sourceId))
        } catch (e) {
          throw new Error('unusable body template')
        }
        const res = await unsafeWindow.fetch(this.varsFor(op, url, sourceId), {
          method: 'POST',
          credentials: 'include',
          headers: { ...headers, 'Content-Type': 'application/json' },
          body,
        })
        if (!res.ok) throw new Error('HTTP ' + res.status)
        const j = await res.json()
        return j?.data?.tweetResult?.result || j?.data?.tweetResultByRestId?.result || null
      }
      const res = await unsafeWindow.fetch(this.varsFor(op, url, sourceId), {
        credentials: 'include',
        headers,
      })
      if (!res.ok) throw new Error('HTTP ' + res.status)
      const j = await res.json()
      return j?.data?.tweetResult?.result || j?.data?.tweetResultByRestId?.result || null
    },

    postSource(bookmarkId, sourceId, result) {
      return new Promise((resolve, reject) => {
        GM_xmlhttpRequest({
          method: 'POST',
          url: SYNC_SOURCE_URL,
          headers: { 'Content-Type': 'application/json' },
          data: JSON.stringify({ bookmark_id: bookmarkId, requested_id: sourceId, source_result: result }),
          timeout: SYNC_TIMEOUT_MS,
          onload: (r) => resolve(r.responseText),
          onerror: reject,
          ontimeout: () => reject(new Error('timeout')),
        })
      })
    },

    // Visit any tweet page first so a TweetDetail/TweetResultByRestId queryId
    // is observed, then press [GATED]. Sources still tombstoned under the
    // owner's session are logged and skipped; the rest attach and download.
    async run() {
      if (this.running) return
      const op = seenOps.has('TweetResultByRestId')
        ? 'TweetResultByRestId'
        : seenOps.has('TweetDetail')
          ? 'TweetDetail'
          : null
      if (!op) {
        UI.updateStatus('OPEN TWEET FIRST', '#ff0033')
        console.log('[TBD] Open any tweet page first so I can reuse its queryId, then press [GATED].')
        return
      }
      const todo = GATED.filter((g) => g.s)
      this.running = true
      UI.updateStatus(`GATED 0/${todo.length}`, '#0ff')
      let done = 0
      for (const g of todo) {
        try {
          const result = await this.fetchSource(op, seenOps.get(op), g.s)
          if (!result) {
            console.log(`[TBD] gated source ${g.s} (bookmark ${g.b}): still tombstoned logged-in`)
          } else {
            const leg = result.legacy || {}
            const media = leg.extended_entities && leg.extended_entities.media
            const card = result.card && result.card.legacy
            const bindKeys = card && card.binding_values
              ? card.binding_values.map((b) => b.key).join(',')
              : ''
            const playerUrl = card && card.binding_values
              ? (card.binding_values.find((b) => /player_url|player_stream_url|amplify.*url|card_url/i.test(b.key)) || {}).value?.string_value || ''
              : ''
            console.log(
              `[TBD] gated source ${g.s}: typename=${result.__typename || '?'} text=${JSON.stringify((leg.full_text || '').slice(0, 60))} media=${media ? media.length : 0} urls=${(leg.entities && leg.entities.urls && leg.entities.urls.length) || 0} card=${(card && (card.name || card.template)) || 'none'} binds=[${bindKeys}] player=${playerUrl.slice(0, 90)}`
            )
            const out = await this.postSource(g.b, g.s, result)
            console.log(`[TBD] gated source ${g.s} (bookmark ${g.b}) -> ${out}`)
          }
        } catch (e) {
          console.log(`[TBD] gated source ${g.s} error: ${(e && e.message) || e}`)
        }
        done++
        UI.updateStatus(`GATED ${done}/${todo.length}`, '#0ff')
        await new Promise((r) => setTimeout(r, 3000))
      }
      this.running = false
      UI.updateStatus('GATED DONE', '#0f0')
    },
  }

  const UI = {
    el: null,
    btn: null,
    statusEl: null,
    forceBtn: null,
    gatedBtn: null,
    timeout: null,
    isForce: false,

    init() {
      this.el = document.createElement('div')
      this.el.style.cssText = `
                position: fixed;
                bottom: 80px;
                left: 20px;
                background: #000;
                color: #0f0;
                padding: 10px 14px;
                border-radius: 4px;
                font-family: "Consolas", "Monaco", "Courier New", monospace;
                font-size: 12px;
                z-index: 999999;
                border: 1px solid #333;
                box-shadow: 0 0 10px rgba(0, 255, 0, 0.1);
                display: flex;
                flex-direction: column;
                gap: 8px;
                min-width: 130px;
                user-select: none;
                letter-spacing: 0.5px;
            `

      const controls = document.createElement('div')
      controls.style.cssText =
        'display: flex; justify-content: space-between; align-items: center; gap: 12px;'

      this.btn = document.createElement('div')
      this.btn.innerText = '[RUN]'
      this.btn.style.cssText =
        'cursor: pointer; font-weight: bold; color: #0f0; text-shadow: 0 0 2px rgba(0,255,0,0.5);'
      this.btn.onclick = () => Scroller.toggle()

      this.forceBtn = document.createElement('div')
      this.forceBtn.innerText = '[FORCE:OFF]'
      this.forceBtn.style.cssText = 'cursor: pointer; color: #666; font-size: 10px;'
      this.forceBtn.title = 'Toggle Force Mode'
      this.forceBtn.onclick = () => this.toggleForce()

      this.gatedBtn = document.createElement('div')
      this.gatedBtn.innerText = '[GATED]'
      this.gatedBtn.style.cssText = 'cursor: pointer; color: #666; font-size: 10px;'
      this.gatedBtn.title = 'Retry gated embedded videos with your session'
      this.gatedBtn.onclick = () => GatedRecovery.run()

      controls.appendChild(this.btn)
      controls.appendChild(this.forceBtn)
      controls.appendChild(this.gatedBtn)

      this.statusEl = document.createElement('div')
      this.statusEl.innerText = '> SYSTEM READY'
      this.statusEl.style.cssText =
        'color: #0f0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; max-width: 150px; border-top: 1px dashed #333; padding-top: 6px; font-size: 11px;'

      this.el.appendChild(controls)
      this.el.appendChild(this.statusEl)

      const monitor = () => {
        if (!document.body) {
          requestAnimationFrame(monitor)
          return
        }
        if (!this.el.parentElement) document.body.appendChild(this.el)

        if (onSyncPage()) {
          this.el.style.display = 'flex'
        } else {
          this.el.style.display = 'none'
          if (Scroller.active) Scroller.stop()
        }
        requestAnimationFrame(monitor)
      }
      monitor()
    },

    updateStatus(text, color = '#0f0') {
      this.statusEl.innerText = `> ${text}`
      this.statusEl.style.color = color

      if (color !== '#0f0' && color !== '#888') {
        if (this.timeout) clearTimeout(this.timeout)
        this.timeout = setTimeout(() => {
          if (Scroller.active) {
            const mode = this.isForce ? 'INFINITE' : 'SMART'
            this.statusEl.innerText = `> SCROLLING:${mode}`
            this.statusEl.style.color = '#0ff'
          } else {
            this.statusEl.innerText = '> SYSTEM READY'
            this.statusEl.style.color = '#0f0'
          }
        }, 2000)
      }
    },

    toggleForce() {
      this.isForce = !this.isForce
      this.forceBtn.innerText = this.isForce ? '[FORCE:ON]' : '[FORCE:OFF]'
      this.forceBtn.style.color = this.isForce ? '#ff9f00' : '#666'
      this.forceBtn.style.textShadow = this.isForce ? '0 0 2px #ff9f00' : 'none'

      if (Scroller.active) {
        this.statusEl.innerText = `> SCROLLING:${this.isForce ? 'INFINITE' : 'SMART'}`
      } else {
        this.updateStatus(
          this.isForce ? 'MODE:FORCE' : 'MODE:SMART',
          this.isForce ? '#ff9f00' : '#888'
        )
      }
    },

    setScrolling(isScrolling) {
      if (isScrolling) {
        this.btn.innerText = '[STOP]'
        this.btn.style.color = '#ff0033'
        this.btn.style.textShadow = '0 0 2px #ff0033'

        const mode = this.isForce ? 'INFINITE' : 'SMART'
        this.statusEl.innerText = `> SCROLLING:${mode}`
        this.statusEl.style.color = '#0ff' // Cyan for active state
        this.el.style.borderColor = '#0ff'
      } else {
        this.btn.innerText = '[RUN]'
        this.btn.style.color = '#0f0'
        this.btn.style.textShadow = '0 0 2px #0f0'

        this.statusEl.innerText = '> HALTED'
        this.statusEl.style.color = '#888'
        this.el.style.borderColor = '#333'
      }
    },

    isForceMode() {
      return this.isForce
    },
  }

  const Scroller = {
    active: false,
    timer: null,

    toggle() {
      if (this.active) this.stop()
      else this.start()
    },

    start() {
      if (this.active) return
      // A fresh run gets a fresh failure budget, so pressing RUN after fixing
      // the backend behaves like a first attempt rather than inheriting an
      // already-exhausted count.
      SyncFailures.reset()
      this.active = true
      UI.setScrolling(true)
      this.loop()
    },

    stop() {
      if (!this.active) return
      this.active = false
      clearTimeout(this.timer)
      UI.setScrolling(false)
    },

    loop() {
      if (!this.active) return
      window.scrollTo(0, document.body.scrollHeight)
      this.timer = setTimeout(() => {
        this.loop()
      }, 5000)
    },
  }

  // The only thing that ever stops a scroll is the backend saying it has seen
  // enough duplicates, so an unreachable backend means that signal never comes.
  // Unattended that would scroll on indefinitely, several requests a minute
  // against x.com under the user's own account, which is precisely the traffic
  // pattern worth not producing. Counting consecutive failures bounds it.
  // No cap is placed on a run that is succeeding: the backend still reporting
  // new tweets means the scroll is doing real work, and cutting that off would
  // truncate a legitimate backfill. State resets on reload, so recovering is
  // just a matter of fixing the backend and letting the next cycle come round.
  const SyncFailures = {
    count: 0,

    reset() {
      this.count = 0
    },

    note(label) {
      this.count++
      if (this.count < MAX_SYNC_FAILURES) {
        UI.updateStatus(`${label} ${this.count}/${MAX_SYNC_FAILURES}`, '#ff0033')
        return
      }
      Scroller.stop()
      // updateStatus reverts to the idle text after a couple of seconds, so the
      // reason a run died would otherwise leave no trace on a tab nobody is
      // watching.
      console.error(`[TBD] ${label} x${this.count}, run aborted.`)
      UI.updateStatus(`ABORTED: ${label}`, '#ff0033')
    },
  }

  // Unattended sync. Loading the bookmarks page issues the Bookmarks GraphQL
  // query on its own, and the interception below picks it up, so a periodic
  // reload is enough to stay current without anyone pressing RUN.
  //
  // A reload rather than a scroll because new bookmarks arrive at the top of the
  // timeline: a tab left open for hours is stale exactly where the new items
  // are, and scrolling only walks further back in time. Once the reload lands
  // and the backend reports something new, the scroller takes over from there.
  // Both work in a hidden tab, which was established by testing rather than
  // inferred from how browsers throttle background tabs.
  const AutoSync = {
    schedule(delay = AUTO_RELOAD_MS) {
      // requestAnimationFrame is frozen in a background tab, so nothing here may
      // depend on the UI monitor loop. setTimeout still fires, throttled to
      // roughly once a minute, which is ample at this cadence.
      setTimeout(() => this.fire(), delay)
    },

    fire() {
      // The path is re-checked at fire time rather than at load time so that
      // client-side navigation into or out of the bookmarks page is handled.
      if (!onSyncPage()) return this.schedule()
      if (!document.hidden) return this.schedule(AUTO_RETRY_MS)
      window.location.reload()
    },
  }

  // Everything here hangs off one string match against an operation name that
  // x.com owns and can rename without notice, and the failure is silent: no
  // match simply means no sync. Naming the operations that were seen and passed
  // over turns the next rename from a mystery into a glance at the console. The
  // set keeps it to one line per operation instead of one per request.
  const ignoredOps = new Set()

  const noteIgnoredOp = (url, headers, body) => {
    GatedRecovery.stash(url, headers, body)
    const op = url.split('?')[0].split('/').pop()
    if (!op || ignoredOps.has(op)) return
    ignoredOps.add(op)
    console.log(`[TBD] GraphQL operation seen and ignored: ${op}`)
  }

  const PageXHR = unsafeWindow.XMLHttpRequest
  const originalOpen = PageXHR.prototype.open
  const originalSend = PageXHR.prototype.send
  const originalSetHeader = PageXHR.prototype.setRequestHeader

  PageXHR.prototype.open = function (method, url) {
    try {
      this._gemini_url = url
      this._gemini_headers = {}
    } catch (e) {}
    return originalOpen.apply(this, arguments)
  }

  // x.com's GraphQL API 403s without its auth headers (bearer + x-csrf-token
  // + client hints), which a bare fetch does not send. Record them per call
  // so the gated recovery can replay the page's own credentials exactly.
  PageXHR.prototype.setRequestHeader = function (name, value) {
    try {
      if (this._gemini_headers) this._gemini_headers[name] = value
    } catch (e) {}
    return originalSetHeader.apply(this, arguments)
  }

  PageXHR.prototype.send = function (data) {
    const self = this
    try {
      if (typeof data === 'string' && data) self._gemini_body = data
    } catch (e) {}
    const onLoad = function () {
      self.removeEventListener('load', onLoad)
      const url = self._gemini_url

      if (typeof url === 'string' && url.includes('Bookmarks') && url.includes('graphql')) {
        const responseData = self.responseText
        if (responseData) {
          GM_xmlhttpRequest({
            method: 'POST',
            url: RAW_SYNC_URL,
            headers: { 'Content-Type': 'application/json' },
            data: responseData,
            timeout: SYNC_TIMEOUT_MS,
            onload: function (response) {
              try {
                const res = JSON.parse(response.responseText)
                if (res.duplicate_limit_reached) {
                  SyncFailures.reset()
                  if (!UI.isForceMode()) {
                    Scroller.stop()
                    UI.updateStatus('LIMIT REACHED', '#ff0033')
                  } else {
                    // Silent continuation in Force Mode
                    console.log(`[TBD] Limit hit (Force). Saved: ${res.saved_count}`)
                  }
                } else if (res.saved_count > 0) {
                  SyncFailures.reset()
                  UI.updateStatus(`SAVED:${res.saved_count}`, '#0f0')
                  // The backend did not find enough duplicates, so this page was
                  // largely new and more probably waits below it. A reload would
                  // only fetch the same first page again, so paginate by
                  // scrolling. Idempotent while a run is already in progress.
                  Scroller.start()
                } else {
                  // Neither new tweets nor the duplicate signal means the
                  // response carried no usable timeline, which is what x.com
                  // returns once it starts rate limiting a scroll. Reading that
                  // as "page was new, keep going" would answer a rate limit with
                  // more requests, so it spends the same budget as an
                  // unreachable backend rather than resetting it.
                  SyncFailures.note('NO DATA')
                }
              } catch (e) {
                SyncFailures.note('BACKEND ERR')
              }
            },
            onerror: function (err) {
              SyncFailures.note('CONN FAILED')
            },
            ontimeout: function () {
              SyncFailures.note('SYNC TIMEOUT')
            },
          })
        }
      } else if (typeof url === 'string' && url.includes('graphql')) {
        noteIgnoredOp(url, self._gemini_headers, self._gemini_body)
      }
    }
    self.addEventListener('load', onLoad)
    return originalSend.apply(this, arguments)
  }

  UI.init()
  AutoSync.schedule()
})()
