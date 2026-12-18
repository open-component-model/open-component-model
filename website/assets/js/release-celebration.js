(() => {
    if (window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
        return;
    }

    const COLORS = ["#38bdf8", "#407bd4", "#fbbf24", "#ffffff", "#60a5fa", "#f59e0b"];
    const canvas = document.createElement("canvas");
    canvas.setAttribute("aria-hidden", "true");
    Object.assign(canvas.style, {
        position: "fixed",
        left: "0",
        bottom: "0",
        width: "100vw",
        height: "100vh",
        pointerEvents: "none",
        zIndex: "1050"
    });
    document.body.appendChild(canvas);

    const ctx = canvas.getContext("2d");
    if (!ctx) {
        canvas.remove();
        return;
    }

    let width = 0;
    let height = 0;
    const resize = () => {
        const dpr = Math.min(window.devicePixelRatio || 1, 2);
        width = window.innerWidth;
        height = window.innerHeight;
        canvas.width = Math.floor(width * dpr);
        canvas.height = Math.floor(height * dpr);
        ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    };
    resize();
    window.addEventListener("resize", resize);

    const rockets = [];
    const sparks = [];

    const spawnRocket = (xRatio, peakRatio, color) => {
        const startX = width * xRatio;
        const peakY = height * peakRatio;
        const speed = 9 + Math.random() * 2.5;
        rockets.push({
            x: startX,
            y: height + 10,
            vx: (Math.random() - 0.5) * 1.6,
            vy: -speed,
            peakY,
            color,
            trail: []
        });
    };

    const burst = (x, y, baseColor) => {
        const count = 34;
        for (let i = 0; i < count; i += 1) {
            const angle = (Math.PI * 2 * i) / count + (Math.random() - 0.5) * 0.2;
            const speed = 1.8 + Math.random() * 4.2;
            sparks.push({
                x,
                y,
                vx: Math.cos(angle) * speed,
                vy: Math.sin(angle) * speed,
                alpha: 1,
                decay: 0.015 + Math.random() * 0.012,
                size: 1.8 + Math.random() * 1.8,
                color: Math.random() < 0.6 ? baseColor : COLORS[Math.floor(Math.random() * COLORS.length)]
            });
        }
    };

    const schedule = [
        { delay: 120, xRatio: 0.2, peakRatio: 0.55, color: "#38bdf8" },
        { delay: 320, xRatio: 0.8, peakRatio: 0.52, color: "#fbbf24" },
        { delay: 560, xRatio: 0.5, peakRatio: 0.42, color: "#407bd4" },
        { delay: 820, xRatio: 0.34, peakRatio: 0.58, color: "#f59e0b" },
        { delay: 1040, xRatio: 0.68, peakRatio: 0.5, color: "#60a5fa" }
    ];

    let pendingLaunches = schedule.length;
    for (const item of schedule) {
        window.setTimeout(() => {
            spawnRocket(item.xRatio, item.peakRatio, item.color);
            pendingLaunches -= 1;
        }, item.delay);
    }

    const tick = () => {
        ctx.clearRect(0, 0, width, height);

        for (let i = rockets.length - 1; i >= 0; i -= 1) {
            const r = rockets[i];
            r.trail.push({ x: r.x, y: r.y });
            if (r.trail.length > 10) {
                r.trail.shift();
            }

            r.x += r.vx;
            r.y += r.vy;
            r.vy += 0.12;

            for (let t = 0; t < r.trail.length; t += 1) {
                const pt = r.trail[t];
                const ratio = (t + 1) / r.trail.length;
                ctx.beginPath();
                ctx.arc(pt.x, pt.y, 2.2 * ratio, 0, Math.PI * 2);
                ctx.fillStyle = r.color;
                ctx.globalAlpha = ratio * 0.65;
                ctx.fill();
            }

            ctx.beginPath();
            ctx.arc(r.x, r.y, 3, 0, Math.PI * 2);
            ctx.fillStyle = "#ffffff";
            ctx.globalAlpha = 1;
            ctx.fill();

            if (r.y <= r.peakY || r.vy >= -1) {
                burst(r.x, r.y, r.color);
                rockets.splice(i, 1);
            }
        }

        for (let i = sparks.length - 1; i >= 0; i -= 1) {
            const s = sparks[i];
            s.x += s.vx;
            s.y += s.vy;
            s.vx *= 0.98;
            s.vy = s.vy * 0.98 + 0.06;
            s.alpha -= s.decay;

            if (s.alpha <= 0) {
                sparks.splice(i, 1);
                continue;
            }

            ctx.beginPath();
            ctx.arc(s.x, s.y, s.size, 0, Math.PI * 2);
            ctx.fillStyle = s.color;
            ctx.globalAlpha = Math.max(0, s.alpha);
            ctx.fill();
        }

        ctx.globalAlpha = 1;

        if (pendingLaunches > 0 || rockets.length > 0 || sparks.length > 0) {
            window.requestAnimationFrame(tick);
        } else {
            window.removeEventListener("resize", resize);
            canvas.remove();
        }
    };

    window.requestAnimationFrame(tick);
})();
