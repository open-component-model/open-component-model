// Animated "Try It Out" terminal for the landing page.
//
// The panel is server-rendered by layouts/home.html, which also carries the
// version and the exact commands per tab (version-aware for Pack, see
// _partials/main/cli-try-command.html; literal tutorial commands for
// sign/transport/deploy) as data attributes on each tab panel. This module
// only replays them; it never decides which commands or version to show, so
// the animation always matches the copyable commands next to it.
//
// The terminal is a tabbed window: Pack / Sign / Transport / Deploy. Each tab
// owns a transcript function below and its own panel of copyable steps.
// Switching a tab cancels the running transcript and autoplays the new one.

const WIDTH = 26; // progress bar cells
const CANCELLED = Symbol("cli-demo-cancelled");

function sleep(ms) {
    return new Promise((resolve) => setTimeout(resolve, ms));
}

// Throw if this run was superseded (tab switch, Replay, Stop). Transcripts let
// it propagate; the orchestrator swallows it, so two transcripts never
// interleave in the same terminal.
function ckpt(cancelled) {
    if (cancelled()) {
        throw CANCELLED;
    }
}

async function pause(ms, cancelled) {
    await sleep(ms);
    ckpt(cancelled);
}

// Colour span from a fixed class; text is composed here from templates, never
// from user input, so assigning it as HTML is safe.
function c(cls, text) {
    return `<span class="cli-demo--${cls}">${text}</span>`;
}

function appendLine(term, cls) {
    const line = document.createElement("div");
    line.className = cls ? `cli-demo__line ${cls}` : "cli-demo__line";
    term.appendChild(line);
    return line;
}

function scrollToBottom(term) {
    term.scrollTop = term.scrollHeight;
}

// Type a shell command character by character behind a blinking cursor.
async function typeCommand(term, text, cancelled) {
    const line = appendLine(term, "cli-demo__line--cmd");
    line.innerHTML = "<span class=\"cli-demo__prompt\">$</span> ";
    const cursor = document.createElement("span");
    cursor.className = "cli-demo__cursor";
    line.appendChild(cursor);
    for (const char of text) {
        ckpt(cancelled);
        cursor.insertAdjacentText("beforebegin", char);
        scrollToBottom(term);
        await sleep(char === " " ? 12 : 18 + Math.random() * 26);
    }
    await sleep(240);
    cursor.remove();
    await pause(160, cancelled);
}

// Print one output line. The html is composed from fixed templates, never from
// user input, so it is safe to assign.
async function printLine(term, html, delay, cancelled) {
    const line = appendLine(term, "cli-demo__line--in");
    line.innerHTML = html;
    scrollToBottom(term);
    await pause(delay === undefined ? 90 : delay, cancelled);
}

async function printLines(term, rows, delay, cancelled) {
    for (const row of rows) {
        await printLine(term, row, delay, cancelled);
    }
}

async function printBlank(term, cancelled) {
    appendLine(term);
    await pause(40, cancelled);
}

// Animate a download-style progress bar that fills in place.
async function printProgress(term, label, cancelled) {
    const line = appendLine(term, "cli-demo__line--in");
    for (let percent = 0; percent <= 100; percent += 4 + Math.floor(Math.random() * 7)) {
        ckpt(cancelled);
        const value = Math.min(percent, 100);
        const done = Math.round((value / 100) * WIDTH);
        const bar = `${"█".repeat(done)
        }<span class="cli-demo__bar-todo">${"░".repeat(WIDTH - done)}</span>`;
        line.innerHTML = `${label}  <span class="cli-demo__progress">${bar}</span> `
            + `<span class="cli-demo--cyan">${value}%</span>`;
        scrollToBottom(term);
        await sleep(55);
        if (value === 100) {
            break;
        }
    }
    await pause(170, cancelled);
}

// Close a transcript: a fresh prompt with a blinking cursor, a beat to read,
// then light up the "go deeper" step.
async function finish(term, setActive, cancelled) {
    const done = appendLine(term, "cli-demo__line--cmd");
    done.innerHTML = "<span class=\"cli-demo__prompt\">$</span> <span class=\"cli-demo__cursor\"></span>";
    scrollToBottom(term);
    await pause(1600, cancelled);
    setActive(3);
}

function treeLines(version) {
    const platforms = ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"];
    const rows = [
        "<span class=\"cli-demo--dim\"> COMPONENT         VERSION  PROVIDER      RESOURCE</span>",
        ` <span class="cli-demo--cyan">└─ ⬡</span> <span class="cli-demo--bold">ocm.software/cli</span>  <span class="cli-demo--bold">${version}</span>   ocm.software`
    ];
    platforms.forEach((platform) => {
        rows.push(`    <span class="cli-demo--dim">├─ 📄</span> <span class="cli-demo--blue">cli</span>           <span class="cli-demo--dim">executable</span>   <span class="cli-demo--violet">${platform}</span>`);
    });
    rows.push(`    <span class="cli-demo--dim">└─ 📦</span> <span class="cli-demo--blue">ocmcli-image</span>  <span class="cli-demo--dim">ociImage</span>     <span class="cli-demo--cyan">ghcr.io/open-component-model/ocm.software/cli:${version}</span>`);
    return rows;
}

// --- Tab transcripts. Each receives { term, cfg, cancelled, setActive }, where
// cfg is the panel's dataset (the commands rendered by Hugo). ---

// Pack: install the CLI, then inspect the public CLI component. Runs as-is.
async function runPack({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await typeCommand(term, cfg.install, cancelled);
    await printLine(term, `${c("dim", "==&gt;")} Detecting platform  ${c("cyan", "darwin/arm64")}`, 240, cancelled);
    await printLine(term, `${c("dim", "==&gt;")} Resolving release  <span class="cli-demo--bold cli-demo--cyan">ocm.software/cli ${cfg.version}</span>`, 300, cancelled);
    await printProgress(term, `${c("dim", "==&gt;")} Downloading ocm ${cfg.version}`, cancelled);
    await printLine(term, `${c("dim", "==&gt;")} Verifying GitHub artifact attestation`, 180, cancelled);
    await printLine(term, `    ${c("green", "✓")} provenance verified  ${c("dim", "(sigstore, keyless)")}`, 300, cancelled);
    await printLine(term, `${c("dim", "==&gt;")} Installing to ${c("cyan", "~/.local/bin/ocm")}`, 240, cancelled);
    await printLine(term, `${c("green", "✔")} ocm ${cfg.version} installed and ready to go!`, 340, cancelled);
    await printBlank(term, cancelled);

    if (cfg.path) {
        await typeCommand(term, cfg.path, cancelled);
    }
    await typeCommand(term, "ocm version", cancelled);
    await printLine(term, c("bold", cfg.version), 480, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await typeCommand(term, cfg.inspect, cancelled);
    await printLine(term, `${c("dim", "==&gt;")} Fetching component descriptor  ${c("dim", "(no credentials needed)")}`, 420, cancelled);
    await printBlank(term, cancelled);
    await printLines(term, treeLines(cfg.version), 140, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✓")} 1 component, 6 resources  ${c("dim", "— signed &amp; transportable anywhere")}`, 200, cancelled);
    await finish(term, setActive, cancelled);
}

// Sign: add an RSASSA-PSS signature, then show it on the descriptor.
async function runSign({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await typeCommand(term, cfg.sign, cancelled);
    await printLine(term, `${c("dim", "level=INFO")} ${c("dim", "msg=\"no signer configured, using default\"")}  ${c("cyan", "algorithm=RSASSA-PSS")}`, 320, cancelled);
    await printBlank(term, cancelled);
    await printLines(term, [
        "digest:",
        `  hashAlgorithm: ${c("bold", "SHA-256")}`,
        "  normalisationAlgorithm: jsonNormalisation/v4alpha3",
        `  value: ${c("cyan", "4e376182b3d5…c355606f")}`,
        "signature:",
        `  algorithm: ${c("violet", "RSASSA-PSS")}`,
        "  mediaType: application/vnd.ocm.signature.rsa.pss",
        `  value: ${c("dim", "9cafe48d6633…(512 bytes)")}`
    ], 120, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✔")} signed successfully  ${c("dim", "name=default")}`, 340, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await typeCommand(term, cfg.verify, cancelled);
    await printBlank(term, cancelled);
    await printLines(term, [
        "  signatures:",
        `  - name: ${c("bold", "default")}`,
        "    digest:",
        `      value: ${c("cyan", "4e376182…c355606f")}`,
        "    signature:",
        `      algorithm: ${c("violet", "RSASSA-PSS")}`
    ], 130, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✓")} signature travels inside the component  ${c("dim", "— verify it anywhere")}`, 220, cancelled);
    await finish(term, setActive, cancelled);
}

// Transport: copy the component version into an OCI registry, then read it back.
async function runTransport({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await typeCommand(term, cfg.transfer, cancelled);
    await printLine(term, "Transferring component versions...", 300, cancelled);
    await printProgress(term, `  ${c("dim", "uploading")}`, cancelled);
    await printLine(term, `  ${c("green", "✓")} simple@1.0.0 ${c("dim", "[Upload]")}`, 220, cancelled);
    await printLine(term, `  ${c("green", "✓")} 1/1 component versions transferred`, 260, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await typeCommand(term, cfg.get, cancelled);
    await printBlank(term, cancelled);
    await printLines(term, [
        c("dim", " NESTING  COMPONENT                            VERSION  PROVIDER      IDENTITY"),
        ` ${c("cyan", "└─")}       ${c("bold", "ocm.software/ocm-k8s-toolkit/simple")}  ${c("bold", "1.0.0")}    ocm.software  ${c("dim", "name=…,version=1.0.0")}`
    ], 160, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✓")} now in your registry  ${c("dim", "— pull it anywhere, even air-gapped")}`, 220, cancelled);
    await finish(term, setActive, cancelled);
}

// Deploy: apply the resource graph, create an instance, watch it reconcile.
async function runDeploy({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await typeCommand(term, cfg.applyRgd, cancelled);
    await printLine(term, `${c("violet", "resourcegraphdefinition.kro.run/simple")} created`, 300, cancelled);
    await printBlank(term, cancelled);
    await typeCommand(term, "kubectl get rgd", cancelled);
    await printLines(term, [
        c("dim", "NAME     APIVERSION   KIND     STATE    AGE"),
        `simple   v1alpha1     Simple   ${c("green", "Active")}   19s`
    ], 150, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await typeCommand(term, cfg.applyInstance, cancelled);
    await printLine(term, `${c("violet", "simple.kro.run/simple")} created`, 300, cancelled);
    await printBlank(term, cancelled);
    await typeCommand(term, "kubectl get simple -w", cancelled);
    await printLine(term, c("dim", "NAME     STATE      SYNCED   AGE"), 120, cancelled);
    await printLine(term, `simple   ${c("cyan", "PENDING")}    False    8s`, 800, cancelled);
    await printLine(term, `simple   ${c("green", "ACTIVE")}     True     2m`, 500, cancelled);
    await printBlank(term, cancelled);
    await typeCommand(term, "kubectl get deployments", cancelled);
    await printLines(term, [
        c("dim", "NAME             READY   UP-TO-DATE   AVAILABLE   AGE"),
        `simple-podinfo   ${c("green", "1/1")}     1            1           3m`
    ], 150, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✔")} Deployed with OCM!`, 300, cancelled);
    await finish(term, setActive, cancelled);
}

const TRANSCRIPTS = {
    pack: runPack,
    sign: runSign,
    transport: runTransport,
    deploy: runDeploy
};

function makeSetActive(panel) {
    return (step) => {
        for (const row of panel.querySelectorAll(".cli-demo__step")) {
            row.classList.toggle("is-active", Number(row.dataset.step) === step);
        }
    };
}

// Reflect playback state on the title-bar control: "Stop" while playing (so the
// reader can halt the animation, WCAG 2.2.2) and "Replay" once it is idle.
function setReplayState(demo, playing) {
    const button = demo.querySelector("[data-cli-replay]");
    if (!button) {
        return;
    }
    button.classList.toggle("is-playing", playing);
    const label = button.querySelector("[data-cli-replay-label]");
    if (label) {
        label.textContent = playing ? "Stop" : "Replay";
    }
    button.setAttribute("aria-label", playing ? "Stop the demo" : "Replay the demo");
}

function wireCopyButtons(demo) {
    for (const button of demo.querySelectorAll("[data-copy]")) {
        button.addEventListener("click", async () => {
            const text = button.getAttribute("data-copy");
            const flash = (cls) => {
                button.classList.add(cls);
                setTimeout(() => button.classList.remove(cls), 1400);
            };
            try {
                if (!navigator.clipboard || !navigator.clipboard.writeText) {
                    throw new Error("Clipboard API unavailable");
                }
                await navigator.clipboard.writeText(text);
                flash("is-copied");
            } catch {
                // Permission denied or no Clipboard API: tell the user to copy manually.
                flash("is-copy-failed");
            }
        });
    }
}

function initDemo(demo) {
    const term = demo.querySelector("[data-cli-term]");
    if (!term) {
        return;
    }
    const tabs = [...demo.querySelectorAll("[data-cli-tab]")];
    const panels = new Map();
    for (const panel of demo.querySelectorAll("[data-cli-panel]")) {
        panels.set(panel.dataset.cliPanel, panel);
    }
    const state = { runId: 0, active: null };

    wireCopyButtons(demo);

    const showPanel = (id) => {
        for (const [pid, panel] of panels) {
            panel.hidden = pid !== id;
        }
        for (const tab of tabs) {
            const on = tab.dataset.cliTab === id;
            tab.setAttribute("aria-selected", on ? "true" : "false");
            tab.tabIndex = on ? 0 : -1;
        }
        state.active = id;
    };

    // Each invocation claims a run id; a later one (tab switch, Replay) changes
    // it, so the running transcript hits ckpt() and unwinds.
    const play = (id) => {
        const transcript = TRANSCRIPTS[id];
        const panel = panels.get(id);
        if (!transcript || !panel) {
            return;
        }
        showPanel(id);
        const runId = state.runId + 1;
        state.runId = runId;
        const cancelled = () => state.runId !== runId;
        setReplayState(demo, true);
        term.innerHTML = "";
        transcript({ term, cfg: panel.dataset, cancelled, setActive: makeSetActive(panel) })
            .then(() => {
                if (!cancelled()) {
                    setReplayState(demo, false);
                }
            })
            .catch((error) => {
                if (error !== CANCELLED) {
                    throw error;
                }
            });
    };

    const stop = () => {
        state.runId += 1;
        for (const cursor of term.querySelectorAll(".cli-demo__cursor")) {
            cursor.remove();
        }
        setReplayState(demo, false);
    };

    tabs.forEach((tab, index) => {
        tab.addEventListener("click", () => {
            play(tab.dataset.cliTab);
        });
        tab.addEventListener("keydown", (event) => {
            let delta;
            if (event.key === "ArrowRight") {
                delta = 1;
            } else if (event.key === "ArrowLeft") {
                delta = -1;
            } else {
                return;
            }
            event.preventDefault();
            const next = tabs[(index + delta + tabs.length) % tabs.length];
            next.focus();
            play(next.dataset.cliTab);
        });
    });

    const replay = demo.querySelector("[data-cli-replay]");
    if (replay) {
        replay.addEventListener("click", () => {
            if (replay.classList.contains("is-playing")) {
                stop();
            } else {
                play(state.active);
            }
        });
    }

    const defaultId = demo.dataset.cliDefault || (tabs[0] && tabs[0].dataset.cliTab);
    showPanel(defaultId);

    const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    if (reduceMotion) {
        return; // leave the terminal empty; the copyable commands stand on their own
    }

    let started = false;
    const observer = new IntersectionObserver((entries) => {
        for (const entry of entries) {
            if (entry.isIntersecting && !started) {
                started = true;
                play(defaultId);
            }
        }
    }, { threshold: 0.35 });
    observer.observe(term);
}

for (const demo of document.querySelectorAll("[data-cli-demo]")) {
    initDemo(demo);
}
