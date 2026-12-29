// ============================================================
// components/image-viewer/image-viewer.js — 图片查看器（缩放 + 拖动）
// ============================================================
// 给一个「视口容器 + 图片」绑定统一的图片查看交互：
//   · 滚轮以鼠标位置为锚点缩放（transform: translate + scale）
//   · 放大后按住拖动平移（pointer events + setPointerCapture）
//   · 双击在「适应窗口 ↔ 100%」之间切换
//   · 底部悬浮工具栏：− / 当前百分比 / + / 适应 / 1:1
//   · 缩小到比视口小时居中，放大后边缘不露白
//
// 约定：
//   · viewport 需要有明确宽高（CSS 由宿主控制）；overflow hidden 等外观见 image-viewer.css
//   · img 是 viewport 里的直接图片元素；组件会把它当作原始尺寸图层（absolute + transform）
//   · 图片加载完成或 viewport 尺寸变化时自动 fit（视口宽高为 0 时跳过）
//
// 用法：
//   const viewer = attachImageViewer(viewport, img);
//   viewer.fit(); viewer.zoomBy(1.25); viewer.zoomTo(1, cx, cy);
//   viewer.reset(); viewer.destroy();

const MIN_SCALE_FACTOR = 0.25;   // 相对 fit 的最小缩放
const MAX_SCALE = 8;             // 最大缩放（绝对倍率）
const ZOOM_STEP = 1.25;          // 按钮 / 滚轮的缩放步进

/**
 * 把平移量钳制到图片边界：图片小于视口时居中，放大后不允许拖出空白。
 * @param {object} state 缩放状态 { scale, tx, ty }
 * @param {number} vw 视口宽
 * @param {number} vh 视口高
 * @param {number} iw 图片原始宽
 * @param {number} ih 图片原始高
 */
function clampPan(state, vw, vh, iw, ih) {
    const w = iw * state.scale;
    const h = ih * state.scale;
    if (w <= vw) state.tx = (vw - w) / 2;
    else state.tx = Math.min(0, Math.max(vw - w, state.tx));
    if (h <= vh) state.ty = (vh - h) / 2;
    else state.ty = Math.min(0, Math.max(vh - h, state.ty));
}

/**
 * 给视口容器和图片元素绑定图片查看交互。
 * @param {HTMLElement} viewport 固定尺寸的查看视口（内含 img）
 * @param {HTMLImageElement} img 图片元素
 * @returns {{fit: Function, zoomTo: Function, zoomBy: Function, reset: Function, destroy: Function, getScale: Function}|null}
 */
export function attachImageViewer(viewport, img) {
    if (!viewport || !img) return null;

    // 同一个视口重复 attach 时先销毁旧实例，避免重复绑定事件 / 工具栏
    if (viewport.__imageViewer) viewport.__imageViewer.destroy();

    const state = {
        scale: 1,
        tx: 0,
        ty: 0,
        fitScale: 1,
        iw: 0,
        ih: 0,
        ready: false,
    };
    let toolbar = null;
    let toolbarCreated = false;
    let scaleLabel = null;
    let resizeObserver = null;
    let drag = null;
    let destroyed = false;

    const viewportSize = () => ({ vw: viewport.clientWidth, vh: viewport.clientHeight });

    const apply = () => {
        img.style.transform = 'translate(' + state.tx + 'px,' + state.ty + 'px) scale(' + state.scale + ')';
        if (scaleLabel) scaleLabel.textContent = Math.round(state.scale * 100) + '%';
    };

    /** 读取图片原始尺寸；没加载完时返回 false */
    const refreshImageSize = () => {
        const iw = img.naturalWidth || 0;
        const ih = img.naturalHeight || 0;
        if (!iw || !ih) return false;
        state.iw = iw;
        state.ih = ih;
        return true;
    };

    const minScale = () => Math.max(0.02, state.fitScale * MIN_SCALE_FACTOR);
    const maxScale = () => Math.max(state.fitScale * MAX_SCALE, MAX_SCALE);

    /** 适应窗口：等比缩放到视口内（小图不放大超过 100%）并居中 */
    const fit = () => {
        if (destroyed) return;
        const { vw, vh } = viewportSize();
        if (!vw || !vh || !refreshImageSize()) return;
        state.fitScale = Math.min(vw / state.iw, vh / state.ih, 1);
        state.scale = state.fitScale;
        clampPan(state, vw, vh, state.iw, state.ih);
        state.ready = true;
        apply();
    };

    /** 缩放到指定倍率（以视口内 (cx, cy) 为锚点；默认视口中心） */
    const zoomTo = (nextScale, cx, cy) => {
        if (destroyed || !state.ready) return;
        const { vw, vh } = viewportSize();
        if (!vw || !vh || !refreshImageSize()) return;
        const target = Math.min(maxScale(), Math.max(minScale(), Number(nextScale) || 1));
        const anchorX = typeof cx === 'number' ? cx : vw / 2;
        const anchorY = typeof cy === 'number' ? cy : vh / 2;
        const ratio = target / state.scale;
        state.tx = anchorX - (anchorX - state.tx) * ratio;
        state.ty = anchorY - (anchorY - state.ty) * ratio;
        state.scale = target;
        clampPan(state, vw, vh, state.iw, state.ih);
        apply();
    };

    /** 按倍率缩放（以视口中心为锚点） */
    const zoomBy = (factor) => zoomTo(state.scale * (Number(factor) || 1));

    /** 重置状态（弹窗关闭 / 换图时用；下次 load 会重新 fit） */
    const reset = () => {
        state.ready = false;
        state.scale = 1;
        state.tx = 0;
        state.ty = 0;
        img.style.transform = '';
        if (scaleLabel) scaleLabel.textContent = '100%';
    };

    // ---------- 事件 ----------
    const onWheel = (e) => {
        if (!state.ready) return;
        e.preventDefault();
        const rect = viewport.getBoundingClientRect();
        // deltaMode：0 像素 / 1 行（按约 16px 换算）/ 2 页（按视口高度换算）
        const unit = e.deltaMode === 1 ? 16 : (e.deltaMode === 2 ? (viewport.clientHeight || 1) : 1);
        // ctrl + wheel 通常来自触控板捏合（Chromium 会把 pinch 映射成 ctrl+wheel），灵敏度更高
        const speed = e.ctrlKey ? 0.01 : 0.0015;
        // 单次事件最多放大/缩小到 2 倍 / 0.5 倍，避免极端 deltaY 一下跳到最小/最大缩放
        const factor = Math.min(2, Math.max(0.5, Math.exp(-e.deltaY * unit * speed)));
        zoomTo(state.scale * factor, e.clientX - rect.left, e.clientY - rect.top);
    };

    const onPointerDown = (e) => {
        if (e.button !== 0) return;
        if (drag) return; // 已有一个指针在拖动（多指触摸时忽略第二根手指）
        if (e.target && e.target.closest && e.target.closest('.image-viewer-toolbar')) return;
        if (!state.ready) return;
        drag = { id: e.pointerId, x: e.clientX, y: e.clientY, tx: state.tx, ty: state.ty };
        viewport.classList.add('is-dragging');
        try { viewport.setPointerCapture(e.pointerId); } catch (_) { /* 忽略 */ }
        e.preventDefault();
    };

    const onPointerMove = (e) => {
        if (!drag || e.pointerId !== drag.id) return;
        const { vw, vh } = viewportSize();
        state.tx = drag.tx + (e.clientX - drag.x);
        state.ty = drag.ty + (e.clientY - drag.y);
        clampPan(state, vw, vh, state.iw, state.ih);
        apply();
    };

    const endDrag = (e) => {
        if (!drag || e.pointerId !== drag.id) return;
        drag = null;
        viewport.classList.remove('is-dragging');
        try { viewport.releasePointerCapture(e.pointerId); } catch (_) { /* 忽略 */ }
    };

    const onDblClick = (e) => {
        if (!state.ready) return;
        if (e.target && e.target.closest && e.target.closest('.image-viewer-toolbar')) return;
        const rect = viewport.getBoundingClientRect();
        const nearFit = Math.abs(state.scale - state.fitScale) < 0.01;
        if (nearFit || state.scale < 0.999) {
            // 适应 / 缩小状态 → 1:1（围绕双击点放大）
            zoomTo(1, e.clientX - rect.left, e.clientY - rect.top);
        } else {
            fit();
        }
    };

    const onToolbarClick = (e) => {
        const btn = e.target && e.target.closest ? e.target.closest('[data-action]') : null;
        if (!btn) return;
        const action = btn.dataset.action;
        if (action === 'out') zoomBy(1 / ZOOM_STEP);
        else if (action === 'in') zoomBy(ZOOM_STEP);
        else if (action === 'fit') fit();
        else if (action === 'actual') zoomTo(1);
        e.stopPropagation();
    };

    const onImageLoad = () => {
        reset();
        fit();
    };

    // ---------- 工具栏 ----------
    toolbar = viewport.querySelector('.image-viewer-toolbar');
    if (!toolbar) {
        toolbar = document.createElement('div');
        toolbar.className = 'image-viewer-toolbar';
        toolbar.innerHTML =
            '<button type="button" class="image-viewer-btn" data-action="out" title="缩小">−</button>' +
            '<span class="image-viewer-scale">100%</span>' +
            '<button type="button" class="image-viewer-btn" data-action="in" title="放大">+</button>' +
            '<button type="button" class="image-viewer-btn" data-action="fit" title="适应窗口">适应</button>' +
            '<button type="button" class="image-viewer-btn" data-action="actual" title="原始大小 100%">1:1</button>';
        viewport.appendChild(toolbar);
        toolbarCreated = true;
    }
    scaleLabel = toolbar.querySelector('.image-viewer-scale');
    toolbar.addEventListener('click', onToolbarClick);

    img.draggable = false;
    viewport.addEventListener('wheel', onWheel, { passive: false });
    viewport.addEventListener('pointerdown', onPointerDown);
    viewport.addEventListener('pointermove', onPointerMove);
    viewport.addEventListener('pointerup', endDrag);
    viewport.addEventListener('pointercancel', endDrag);
    viewport.addEventListener('dblclick', onDblClick);
    img.addEventListener('load', onImageLoad);

    // 容器尺寸变化（弹窗从隐藏变显示、窗口缩放）时：未就绪就 fit，
    // 已就绪则只重新钳制一次平移，保持当前缩放/位置。
    if (typeof ResizeObserver === 'function') {
        resizeObserver = new ResizeObserver(() => {
            if (destroyed) return;
            const { vw, vh } = viewportSize();
            if (!vw || !vh) return;
            if (!state.ready) fit();
            else {
                clampPan(state, vw, vh, state.iw, state.ih);
                apply();
            }
        });
        resizeObserver.observe(viewport);
    }

    // 图片可能已经加载完成（同一 data URL 二次设置或本地缓存）
    if (img.complete && img.naturalWidth > 0) fit();

    const api = {
        fit,
        zoomTo,
        zoomBy,
        reset,
        getScale: () => state.scale,
        destroy: () => {
            if (destroyed) return;
            destroyed = true;
            img.style.transform = '';
            if (resizeObserver) { resizeObserver.disconnect(); resizeObserver = null; }
            viewport.removeEventListener('wheel', onWheel);
            viewport.removeEventListener('pointerdown', onPointerDown);
            viewport.removeEventListener('pointermove', onPointerMove);
            viewport.removeEventListener('pointerup', endDrag);
            viewport.removeEventListener('pointercancel', endDrag);
            viewport.removeEventListener('dblclick', onDblClick);
            img.removeEventListener('load', onImageLoad);
            if (toolbar) {
                toolbar.removeEventListener('click', onToolbarClick);
                if (toolbarCreated) toolbar.remove();
            }
            if (viewport.__imageViewer === api) delete viewport.__imageViewer;
        },
    };
    viewport.__imageViewer = api;
    return api;
}
