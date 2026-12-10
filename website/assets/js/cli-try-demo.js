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
        await sleep(char === " " ? 4 : 5 + Math.random() * 8);
    }
    await sleep(85);
    cursor.remove();
    await pause(55, cancelled);
}

// Print one output line. The html is composed from fixed templates, never from
// user input, so it is safe to assign.
async function printLine(term, html, delay, cancelled) {
    const line = appendLine(term, "cli-demo__line--in");
    line.innerHTML = html;
    scrollToBottom(term);
    await pause(delay === undefined ? 65 : delay, cancelled);
}

async function printLines(term, rows, delay, cancelled) {
    for (const row of rows) {
        await printLine(term, row, delay, cancelled);
    }
}

async function printBlank(term, cancelled) {
    appendLine(term);
    await pause(28, cancelled);
}

// Animate a download-style progress bar that fills in place.
async function printProgress(term, label, cancelled) {
    const line = appendLine(term, "cli-demo__line--in");
    for (let percent = 0; percent <= 100; percent = Math.min(100, percent + 4 + Math.floor(Math.random() * 7))) {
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

// Mirrors `ocm get cv … -o widetree` for the public CLI component: one table
// whose columns are padded to their widest cell, like the real renderer.
function treeLines(version) {
    const header = ["NESTING", "COMPONENT", "NAME", "VERSION", "PROVIDER", "TYPE", "RELATION", "IDENTITY"];
    const executable = (platform) => ["   ├─", "", "cli", version, "", "executable", "external", `architecture=${platform.arch},os=${platform.os},version=${version}`];
    const platforms = [
        { os: "linux", arch: "amd64" }, { os: "linux", arch: "arm64" },
        { os: "darwin", arch: "amd64" }, { os: "darwin", arch: "arm64" },
        { os: "windows", arch: "amd64" }, { os: "windows", arch: "arm64" }
    ];
    const image = (nesting, name) => [nesting, "", name, version, "", "ociImage", "local", `version=${version}`];
    const rows = [
        ["└─ ●", "ocm.software/cli", "", version, "ocm.software", "", "", `version=${version}`],
        ...platforms.map(executable),
        image("   ├─", "image"),
        image("   └─", "image-slim")
    ];
    const widths = header.map((_, col) => Math.max(header[col].length, ...rows.map((row) => [...row[col]].length)));
    const pad = (text, col) => text + " ".repeat(widths[col] - [...text].length);
    const render = (row) => ` ${row.map(pad).join("  ")}`;
    return [
        c("dim", render(header)),
        ...rows.map((row) => render(row))
    ];
}

// --- Tab transcripts. Each receives { term, cfg, cancelled, setActive }, where
// cfg is the panel's dataset (the commands rendered by Hugo). ---

// Install CLI: install the binary, then inspect the public CLI component. Runs as-is.
async function runInstall({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await typeCommand(term, cfg.install, cancelled);
    // Mirrors install-cli.sh output for an authenticated `gh` (attestation
    // check) and a ~/.local/bin that is not yet on PATH (the [WARN] block).
    const info = c("dim", "[INFO]");
    const warn = c("amber", "[WARN]");
    const bin = "/Users/you/.local/bin";
    const rc = "/Users/you/.zshrc";
    await printLine(term, `${info}  Downloading metadata https://api.github.com/repos/open-component-model/open-component-model/releases?per_page=100`, 240, cancelled);
    await printLine(term, `${info}  Using <span class="cli-demo--bold cli-demo--cyan">${cfg.version}</span> as release`, 300, cancelled);
    await printLine(term, `${info}  Downloading binary https://github.com/open-component-model/open-component-model/releases/download/v${cfg.version}/ocm-darwin-arm64`, 420, cancelled);
    await printLine(term, `${info}  Verifying binary attestation...`, 180, cancelled);
    await printLine(term, `${info}  Attestation verification successful`, 300, cancelled);
    await printLine(term, `${info}  Installing ocm to ${c("cyan", `${bin}/ocm`)}`, 240, cancelled);
    await printLine(term, `${warn}  ${bin} is not in your PATH.`, 60, cancelled);
    await printLine(term, `${warn}  Add it by adding this line to your shell profile`, 60, cancelled);
    await printLine(term, `${warn}  (e.g. ~/.zshrc for zsh, or ~/.bashrc / ~/.profile for bash / sh):`, 60, cancelled);
    await printLine(term, `${warn}  `, 60, cancelled);
    await printLine(term, `${warn}    echo 'export PATH="$PATH:${bin}"' &gt;&gt; "${rc}" &amp;&amp; source "${rc}"`, 60, cancelled);
    await printLine(term, `${warn}  `, 60, cancelled);
    await printLine(term, `${info}  OCM CLI ${c("green", `v${cfg.version}`)} installed to ${c("cyan", `${bin}/ocm`)}`, 340, cancelled);
    await printBlank(term, cancelled);

    if (cfg.path) {
        await typeCommand(term, cfg.path, cancelled);
    }
    await typeCommand(term, "ocm version", cancelled);
    await printLine(term, "OCM CLI (Open Component Model v2)", 120, cancelled);
    await printLine(term, `  Version:  ${c("bold", cfg.version)}`, 480, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await typeCommand(term, cfg.inspect, cancelled);
    await printLines(term, treeLines(cfg.version), 140, cancelled);
    await printBlank(term, cancelled);
    await finish(term, setActive, cancelled);
}

// Pack: describe one local file in a component-constructor.yaml and build a CTF
// archive with `ocm add cv`, then read the component version back from disk.
async function runPack({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await printLine(term, c("dim", "# describe what to pack: one local file becomes a resource"), 180, cancelled);
    await typeCommand(term, "echo \"hello from OCM\" > my-local-resource.txt", cancelled);
    await typeCommand(term, "cat component-constructor.yaml", cancelled);
    await printLines(term, [
        "components:",
        "- name: github.com/acme.org/helloworld",
        "  version: 1.0.0",
        "  provider:",
        "    name: acme.org",
        "  resources:",
        `    - name: ${c("blue", "mylocalfile")}`,
        "      type: blob",
        "      input:",
        "        type: File/v1",
        "        path: ./my-local-resource.txt"
    ], 85, cancelled);
    await typeCommand(term, cfg.add, cancelled);
    await printLines(term, [
        c("dim", " COMPONENT                      │ VERSION │ PROVIDER"),
        c("dim", "────────────────────────────────┼─────────┼──────────"),
        ` ${c("bold", "github.com/acme.org/helloworld")} │ ${c("bold", "1.0.0")}   │ acme.org`
    ], 140, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await printLine(term, c("dim", "# the component version now lives in a CTF archive on disk:"), 240, cancelled);
    await typeCommand(term, cfg.get, cancelled);
    await printLines(term, [
        c("dim", "COMPONENT                      │ VERSION │ PROVIDER"),
        c("dim", "───────────────────────────────┼─────────┼──────────"),
        `${c("bold", "github.com/acme.org/helloworld")} │ ${c("bold", "1.0.0")}   │ acme.org`
    ], 140, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✔")} packed into a CTF archive  ${c("dim", "— ready to sign and transport")}`, 260, cancelled);
    await finish(term, setActive, cancelled);
}

// Sign: show the keys on disk, add an RSASSA-PSS signature, then show it on the
// descriptor. Digest is the full SHA-256; the RSA signature is ~1024 hex chars,
// so it is abbreviated the way the signing guide abbreviates it.
async function runSign({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await typeCommand(term, "ls keys/", cancelled);
    await printLine(term, `${c("blue", "private-key.pem")}  ${c("blue", "public-key.pem")}`, 220, cancelled);
    await typeCommand(term, cfg.sign, cancelled);
    await printLine(term, `${c("dim", "level=INFO")} ${c("dim", "msg=\"no signer configured, using default\"")}  ${c("cyan", "algorithm=RSASSA-PSS")}`, 320, cancelled);
    await printBlank(term, cancelled);
    await printLines(term, [
        "digest:",
        `  hashAlgorithm: ${c("bold", "SHA-256")}`,
        "  normalisationAlgorithm: jsonNormalisation/v4alpha3",
        `  value: ${c("cyan", "4e376182b3d535143e8e009b1e467df3a5b0c1f912c71ae432200654c355606f")}`,
        "name: default",
        "signature:",
        `  algorithm: ${c("violet", "RSASSA-PSS")}`,
        "  mediaType: application/vnd.ocm.signature.rsa.pss",
        `  value: ${c("dim", "9cafe48d6633b3889c445ac06e6b9d1e108126de28ea8e8c33a0821907f3933b…")}`
    ], 120, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✔")} signed successfully  ${c("dim", "name=default")}`, 340, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await typeCommand(term, cfg.verify, cancelled);
    await printBlank(term, cancelled);
    await printLines(term, [
        "  signatures:",
        "  - digest:",
        `      hashAlgorithm: ${c("bold", "SHA-256")}`,
        "      normalisationAlgorithm: jsonNormalisation/v4alpha3",
        `      value: ${c("cyan", "4e376182b3d535143e8e009b1e467df3a5b0c1f912c71ae432200654c355606f")}`,
        `    name: ${c("bold", "default")}`,
        "    signature:",
        `      algorithm: ${c("violet", "RSASSA-PSS")}`,
        "      mediaType: application/vnd.ocm.signature.rsa.pss",
        `      value: ${c("dim", "9cafe48d6633b3889c445ac06e6b9d1e108126de28ea8e8c33a0821907f3933b…")}`
    ], 120, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✓")} signature travels inside the component  ${c("dim", "— verify it anywhere")}`, 220, cancelled);
    await finish(term, setActive, cancelled);
}

// Transport: show the local CTF on disk, read it locally, copy it into an OCI
// registry, then read it back from there — the local → remote story.
async function runTransport({ term, cfg, cancelled, setActive }) {
    const tree = [
        c("dim", " NESTING  COMPONENT                            VERSION  PROVIDER"),
        ` ${c("cyan", "└─")}       ${c("bold", "github.com/acme.org/helloworld")}  ${c("bold", "1.0.0")}    acme.org`
    ];
    setActive(1);
    await typeCommand(term, "ls transport-archive/", cancelled);
    await printLine(term, `${c("blue", "artifact-index.json")}  ${c("blue", "blobs/")}`, 220, cancelled);
    await typeCommand(term, "ocm get cv transport-archive//github.com/acme.org/helloworld:1.0.0", cancelled);
    await printLines(term, tree, 150, cancelled);
    await printBlank(term, cancelled);
    await typeCommand(term, cfg.transfer, cancelled);
    await printLine(term, "Transferring component versions...", 300, cancelled);
    await printProgress(term, `  ${c("dim", "uploading")}`, cancelled);
    await printLine(term, `  ${c("green", "✓")} helloworld@1.0.0 ${c("dim", "[Upload]")}`, 220, cancelled);
    await printLine(term, `  ${c("green", "✓")} 1/1 component versions transferred`, 260, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await typeCommand(term, cfg.get, cancelled);
    await printLines(term, tree, 150, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✓")} local CTF → your registry  ${c("dim", "— pull it from there anywhere")}`, 220, cancelled);
    await finish(term, setActive, cancelled);
}

// Deploy: in the cluster you don't roll out by hand. The platform defined a
// reusable type once; you declare one small instance and the OCM controller
// pulls, verifies and reconciles your component. We show the instance, the
// controller's Component turning Ready (your exact version), then the workload.
async function runDeploy({ term, cfg, cancelled, setActive }) {
    setActive(1);
    await printLine(term, c("dim", "# no manual rollout — an OCM controller watches your registry, pulls the"), 150, cancelled);
    await printLine(term, c("dim", "# component, verifies its integrity and reconciles it into the cluster"), 150, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, c("dim", "# the platform defined a reusable \"Simple\" type once (a kro graph);"), 150, cancelled);
    await printLine(term, c("dim", "# you just declare an instance of it:"), 150, cancelled);
    await typeCommand(term, "cat instance.yaml", cancelled);
    await printLines(term, [
        "apiVersion: kro.run/v1alpha1",
        `${c("violet", "kind:")} Simple`,
        "metadata:",
        "  name: simple",
        "spec:",
        `  message: ${c("cyan", "\"Deployed with OCM!\"")}`
    ], 110, cancelled);
    await typeCommand(term, cfg.apply, cancelled);
    await printLine(term, `${c("violet", "simple.kro.run/simple")} created`, 300, cancelled);
    await printBlank(term, cancelled);

    setActive(2);
    await printLine(term, c("dim", "# the controller resolves and verifies your exact component version in-cluster:"), 260, cancelled);
    await typeCommand(term, cfg.verify, cancelled);
    await printLines(term, [
        c("dim", "NAME               COMPONENT                            VERSION  READY"),
        `simple-component   ocm.software/ocm-k8s-toolkit/simple  1.0.0    ${c("green", "True")}`
    ], 150, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, c("dim", "# simple-component's Helm chart is rolled out as a Deployment:"), 220, cancelled);
    await typeCommand(term, "kubectl get deployments", cancelled);
    await printLines(term, [
        c("dim", "NAME             READY   UP-TO-DATE   AVAILABLE"),
        `simple-podinfo   ${c("green", "1/1")}     1            1`
    ], 150, cancelled);
    await printLine(term, c("dim", "# simple-podinfo runs the Helm chart from component ocm.software/ocm-k8s-toolkit/simple:1.0.0"), 240, cancelled);
    await printBlank(term, cancelled);
    await printLine(term, `${c("green", "✔")} your component is running  ${c("dim", "— pulled & verified by the controller, no manual deploy")}`, 300, cancelled);
    await finish(term, setActive, cancelled);
}

const TRANSCRIPTS = {
    install: runInstall,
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
    // One polite live region per demo so screen readers hear copy success/failure;
    // a native button click announces nothing about the async clipboard result.
    let status = demo.querySelector("[data-cli-copy-status]");
    if (!status) {
        status = document.createElement("span");
        status.className = "visually-hidden";
        status.setAttribute("role", "status");
        status.setAttribute("aria-live", "polite");
        status.setAttribute("data-cli-copy-status", "");
        demo.appendChild(status);
    }
    for (const button of demo.querySelectorAll("[data-copy]")) {
        button.addEventListener("click", async () => {
            const text = button.getAttribute("data-copy");
            const flash = (cls) => {
                button.classList.add(cls);
                setTimeout(() => button.classList.remove(cls), 1400);
            };
            // Clear first so an identical repeat message is still re-announced.
            const announce = (msg) => {
                status.textContent = "";
                requestAnimationFrame(() => {
                    status.textContent = msg;
                });
            };
            try {
                if (!navigator.clipboard || !navigator.clipboard.writeText) {
                    throw new Error("Clipboard API unavailable");
                }
                await navigator.clipboard.writeText(text);
                flash("is-copied");
                announce("Command copied to clipboard.");
            } catch {
                flash("is-copy-failed");
                announce("Copy failed. Select the command and copy it manually.");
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

    const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;

    // Each invocation claims a run id; a later one (tab switch, Replay) changes
    // it, so the running transcript hits ckpt() and unwinds.
    const play = (id) => {
        const transcript = TRANSCRIPTS[id];
        const panel = panels.get(id);
        if (!transcript || !panel) {
            return;
        }
        showPanel(id);
        if (reduceMotion) {
            return; // panel switched; skip animation in reduced-motion mode
        }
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

    let userInteracted = false;

    tabs.forEach((tab, index) => {
        tab.addEventListener("click", () => {
            userInteracted = true;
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
            userInteracted = true;
            play(next.dataset.cliTab);
        });
    });

    const replay = demo.querySelector("[data-cli-replay]");
    if (replay) {
        replay.addEventListener("click", () => {
            userInteracted = true;
            if (replay.classList.contains("is-playing")) {
                stop();
            } else {
                play(state.active);
            }
        });
    }

    const defaultId = demo.dataset.cliDefault || (tabs[0] && tabs[0].dataset.cliTab);
    showPanel(defaultId);

    if (reduceMotion) {
        return; // play() already skips animation; observer would only auto-start it
    }

    // Reveal the terminal body and Replay control only once JS can animate them;
    // without JS or with reduced motion they stay hidden and the copyable steps stand alone.
    demo.classList.add("is-animated");

    let started = false;
    const observer = new IntersectionObserver((entries) => {
        for (const entry of entries) {
            if (entry.isIntersecting && !started && !userInteracted) {
                started = true;
                observer.disconnect();
                play(defaultId);
            }
        }
    }, { threshold: 0.35 });
    observer.observe(term);
}

for (const demo of document.querySelectorAll("[data-cli-demo]")) {
    initDemo(demo);
}
