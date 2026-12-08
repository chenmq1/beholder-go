// 列表页批量查验编排：
//   对当前页未查验（status 为空）的行，串行执行：
//   触发后台捕获 Phalcon trace → 轮询等就绪 → 解析 → classifySolidary 判定 注/抽/烧/无 →
//   PATCH /api/pairs/sync-burn/input 回写 status + input → 就地刷新本行 DOM。
// 依赖（均在本页加载顺序之内）：
//   chain_links.js  → phalconTxUrl(chainId, txHash)
//   solidary_sync.js → classifySolidary(trace)
//   列表页内联脚本  → state.content / state.chainId / renderTable / escapeHtml
(function () {
    "use strict";

    const API_LIST = "/api/extension/captures";
    const API_INPUT = "/api/pairs/sync-burn/input";
    const TRACE_SUFFIX = "/api/explorer/v2/onchain/tx/trace";
    const LABEL_SUFFIX = "/api/explorer/v2/onchain/tx/address-label";

    const batch = {
        running: false,
        stop: false,
        queue: [],
        idx: 0,
        stats: { ok: 0, fail: 0, skip: 0 },
        gapMs: 15000
    };

    // ---------- 与 capture_view 对齐的最小工具子集 ----------
    function decodeBody(body, enc) {
        if (!body) return "";
        if (enc === "base64") {
            try { return atob(body); } catch (e) { return body; }
        }
        return body;
    }
    function urlEndsWith(u, suffix) {
        if (!u) return false;
        try { return new URL(u).pathname.endsWith(suffix); } catch (e) { return String(u).endsWith(suffix); }
    }
    const isTraceUrl = (u) => urlEndsWith(u, TRACE_SUFFIX);
    const isLabelUrl = (u) => urlEndsWith(u, LABEL_SUFFIX);
    function parsePayload(reqBody, enc) {
        const raw = decodeBody(reqBody, enc);
        if (!raw) return {};
        try { return JSON.parse(raw) || {}; } catch (e) { return {}; }
    }
    function tryParseTrace(text) {
        if (!text) return null;
        let obj;
        try { obj = JSON.parse(text); } catch (e) { return null; }
        if (!obj || !Array.isArray(obj.nodeInfos) || obj.nodeInfos.length === 0) return null;
        return obj;
    }
    function sleep(ms) { return new Promise(r => setTimeout(r, ms)); }

    // 可被停止信号中断的等待：每 200ms 检查一次 batch.stop，点停止无需傻等满 15s
    function sleepGap(ms) {
        return new Promise(resolve => {
            const start = Date.now();
            const tick = () => {
                if (batch.stop || Date.now() - start >= ms) return resolve();
                setTimeout(tick, 200);
            };
            tick();
        });
    }

    // ---------- 触发 / 等待 / 解析 ----------
    // 通知扩展后台静默打开 Phalcon 并捕获（content.js 转发，不开 capture-view 标签页）
    function triggerCapture(phalconUrl) {
        window.postMessage({ type: "BEHOLDER_CAPTURE", url: phalconUrl }, "*");
    }

    async function getMaxCaptureId() {
        try {
            const resp = await fetch(API_LIST);
            const data = await resp.json();
            const list = data.captures || [];
            return list.length ? Math.max.apply(null, list.map(c => c.id || 0)) : 0;
        } catch (e) { return 0; }
    }

    // 轮询后端，等该 txHash 的 trace + label 捕获都到齐（仅认 afterId 之后的新捕获）
    async function waitForCapture(txHash, afterId) {
        const target = String(txHash).toLowerCase();
        const hashCache = new Map();
        while (true) {
            if (batch.stop) return { stopped: true };
            let traceId = null, labelId = null;
            try {
                const resp = await fetch(API_LIST);
                const data = await resp.json();
                if (resp.ok) {
                    for (const c of (data.captures || [])) {
                        if (!isTraceUrl(c.url) && !isLabelUrl(c.url)) continue;
                        if (afterId != null && (c.id || 0) <= afterId) continue;
                        let h = hashCache.get(c.id);
                        if (h === undefined) {
                            const r = await fetch(API_LIST + "?id=" + encodeURIComponent(c.id));
                            const d = await r.json();
                            const cc = (d.captures || [])[0];
                            h = cc ? (parsePayload(cc.requestBody, cc.requestEncoding).txnHash || "") : "";
                            if (h) hashCache.set(c.id, h);
                        }
                        if (!h || h.toLowerCase() !== target) continue;
                        if (isTraceUrl(c.url)) traceId = c.id;
                        else labelId = c.id;
                    }
                }
            } catch (e) { /* 后端暂不可达，继续轮询 */ }
            if (traceId != null && labelId != null) return { traceId, labelId };
            await sleep(1000);
        }
    }

    async function fetchCapture(id) {
        const resp = await fetch(API_LIST + "?id=" + encodeURIComponent(id));
        const data = await resp.json();
        if (!resp.ok) throw new Error((data && data.error) || ("HTTP " + resp.status));
        return (data.captures || [])[0];
    }

    async function loadTrace(traceId, labelId, txHash) {
        const tc = await fetchCapture(traceId);
        if (!tc) throw new Error("trace capture 不存在");
        const body = decodeBody(tc.responseBody, tc.responseEncoding);
        const trace = tryParseTrace(body);
        if (!trace) throw new Error("响应体不是 trace JSON");

        let labels = [];
        if (labelId != null) {
            try {
                const lc = await fetchCapture(labelId);
                if (lc) {
                    const p = parsePayload(lc.requestBody, lc.requestEncoding);
                    if (p.txnHash && String(p.txnHash).toLowerCase() === String(txHash).toLowerCase()) {
                        const obj = JSON.parse(decodeBody(lc.responseBody, lc.responseEncoding) || "{}");
                        if (Array.isArray(obj.labels)) labels = obj.labels;
                    }
                }
            } catch (e) { /* label 解析失败不致命 */ }
        }
        return { trace: trace };
    }

    async function patchInput(chainId, address, status, input) {
        const resp = await fetch(API_INPUT, {
            method: "PATCH",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ chainId: chainId, address: address, status: status, input: input })
        });
        if (!resp.ok) {
            let msg = "HTTP " + resp.status;
            try { const d = await resp.json(); if (d && d.error) msg = d.error; } catch (e) {}
            throw new Error(msg);
        }
        return true;
    }

    // ---------- 单行处理 ----------
    async function processRow(row) {
        const chainId = state.chainId;
        const txHash = row.syncTxHash;
        const address = row.address;
        if (!txHash) return { ok: false, reason: "无 syncTxHash", error: "no_tx" };

        const phalconUrl = phalconTxUrl(chainId, txHash);
        const afterId = await getMaxCaptureId();
        triggerCapture(phalconUrl);

        const got = await waitForCapture(txHash, afterId);
        if (got && got.stopped) return { ok: false, reason: "已停止", error: "stopped" };

        let parsed;
        try {
            parsed = await loadTrace(got.traceId, got.labelId, txHash);
        } catch (e) {
            return { ok: false, reason: "解析失败: " + e.message, error: "parse" };
        }

        const result = classifySolidary(parsed.trace);
        try {
            await patchInput(chainId, address, result.status, result.input);
        } catch (e) {
            return { ok: false, reason: "写库失败: " + e.message, error: "patch" };
        }
        return { ok: true, status: result.status, input: result.input, reason: result.reason };
    }

    // ---------- UI ----------
    function log(msg, cls) {
        const el = document.getElementById("batchLog");
        if (!el) return;
        const line = document.createElement("div");
        line.className = "batch-log-line" + (cls ? " " + cls : "");
        line.textContent = msg;
        el.appendChild(line);
        el.scrollTop = el.scrollHeight;
    }
    function updateProgress() {
        const el = document.getElementById("batchProgress");
        if (el) {
            el.textContent = batch.idx + "/" + batch.queue.length +
                " · 成功 " + batch.stats.ok + " · 失败 " + batch.stats.fail + " · 跳过 " + batch.stats.skip;
        }
    }
    // 就地刷新某行的 status / input 单元格（列序：status=第14列 index13，input=第15列 index14）
    function updateRowDom(address, status, input) {
        const row = (state.content || []).find(r => r.address === address);
        if (row) { row.status = status; row.input = input; }
        let tr;
        try { tr = document.querySelector('#tbody tr[data-addr="' + CSS.escape(address) + '"]'); }
        catch (e) { tr = null; }
        if (!tr) return;
        const cells = tr.querySelectorAll("td");
        if (cells[13]) cells[13].textContent = (status == null ? "" : status);
        if (cells[14]) {
            cells[14].innerHTML = input ? '<span class="input-preview">' + escapeHtml(input) + '</span>' : "";
            cells[14].setAttribute("title", escapeHtml(input || ""));
        }
    }

    async function runBatch() {
        batch.running = true;
        batch.stop = false;
        const startBtn = document.getElementById("batchStartBtn");
        const stopBtn = document.getElementById("batchStopBtn");
        if (startBtn) startBtn.disabled = true;
        if (stopBtn) stopBtn.disabled = false;

        log("开始批量查验，共 " + batch.queue.length + " 条（已排除 status 有值的行）。串行处理，每条间隔 15 秒限流；捕获未就绪则持续等待（点停止可中断）。");
        for (batch.idx = 0; batch.idx < batch.queue.length; batch.idx++) {
            if (batch.stop) { log("已手动停止"); break; }
            const row = batch.queue[batch.idx];
            updateProgress();
            const short = String(row.syncTxHash || "").slice(0, 10);
            const addrShort = String(row.address || "").slice(0, 8);
            log("→ [" + (batch.idx + 1) + "/" + batch.queue.length + "] " + short + " " + addrShort + "… 查验中");

            let res;
            try { res = await processRow(row); }
            catch (e) { res = { ok: false, reason: "异常: " + e.message, error: "ex" }; }

            if (res.ok) {
                batch.stats.ok++;
                updateRowDom(row.address, res.status, res.input);
                log("  ✓ " + short + " → " + res.reason + " status=" + res.status, "ok");
            } else {
                if (res.error === "stopped") {
                    log("  ⊘ " + short + " → " + res.reason);
                    break;
                }
                batch.stats.fail++;
                log("  ✗ " + short + " → " + res.reason, "fail");
            }
            updateProgress();
            // 每条处理完间隔 15s，降低对 blocksec 的请求频率；最后一条或已停止则不等
            if (batch.gapMs > 0 && batch.idx < batch.queue.length - 1 && !batch.stop) {
                await sleepGap(batch.gapMs);
            }
        }
        batch.running = false;
        if (startBtn) startBtn.disabled = false;
        if (stopBtn) stopBtn.disabled = true;
        log("批量查验结束。成功 " + batch.stats.ok + "，失败 " + batch.stats.fail + "，跳过 " + batch.stats.skip);
    }

    window.startBatchVerify = function () {
        if (batch.running) return;
        const all = state.content || [];
        // status == null 命中 null/undefined（未查验）；0/100/200/300 为已查验，排除
        batch.queue = all.filter(r => r.status == null);
        batch.idx = 0;
        batch.stats = { ok: 0, fail: 0, skip: 0 };
        const logEl = document.getElementById("batchLog");
        if (logEl) logEl.innerHTML = "";
        if (!batch.queue.length) {
            log("当前页没有待查验的行（status 均已有值）。");
            updateProgress();
            return;
        }
        runBatch();
    };
    window.stopBatchVerify = function () { batch.stop = true; };
})();
