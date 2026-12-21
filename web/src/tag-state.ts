// Tag helpers shared by the editor, the list page and the tag manager.
// Nothing in this module touches the DOM at import time so node:test can load
// it without a browser environment.

export type TagOption = { id: string; name: string };

export type ExposureTag = {
	id: string;
	name: string;
	lifetimes: string[];
};

export type ExposureChallenge = {
	confirmation: string;
	tags: ExposureTag[];
};

// sharedLabels returns the names of the saved tags that are currently shared,
// in saved order. A tag removed from the note disappears from the banner, and
// a tag whose last link expired or was revoked disappears as soon as the
// server stops reporting it in sharedTagIds.
export function sharedLabels(
	tags: ReadonlyArray<TagOption>,
	savedTagIds: readonly string[],
	sharedTagIds: readonly string[],
): string[] {
	const shared = new Set(sharedTagIds);
	const names = new Map(tags.map((tag) => [tag.id, tag.name]));
	const labels: string[] = [];
	for (const id of savedTagIds) {
		if (!shared.has(id)) continue;
		const name = names.get(id);
		if (name !== undefined) labels.push(name);
	}
	return labels;
}

// sameTagSet reports whether two membership lists contain the same ids, no
// matter the order. Tag writes are keyed off this, not array identity.
export function sameTagSet(a: readonly string[], b: readonly string[]): boolean {
	if (a.length !== b.length) return false;
	const set = new Set(a);
	if (set.size !== a.length) return false;
	return b.every((id) => set.has(id));
}

export function lifetimeLabel(lifetime: string): string {
	if (lifetime === "30m") return "30 分钟";
	if (lifetime === "long") return "长期";
	return lifetime;
}

// parseExposureChallenge reads the server's 409 body. It returns null unless
// the server actually asked for an exposure confirmation; the confirmation
// token and the affected tags/lifetimes always come from that body, never
// from anything the client reconstructed.
export function parseExposureChallenge(body: unknown): ExposureChallenge | null {
	if (typeof body !== "object" || body === null) return null;
	const b = body as Record<string, unknown>;
	const err = b.error;
	if (typeof err !== "object" || err === null) return null;
	if ((err as Record<string, unknown>).code !== "tag_exposure_confirmation_required") return null;
	if (typeof b.confirmation !== "string" || b.confirmation === "") return null;
	if (!Array.isArray(b.tags)) return null;
	const tags: ExposureTag[] = [];
	for (const item of b.tags) {
		if (typeof item !== "object" || item === null) return null;
		const t = item as Record<string, unknown>;
		if (typeof t.id !== "string" || typeof t.name !== "string" || !Array.isArray(t.lifetimes)) return null;
		if (!t.lifetimes.every((l) => typeof l === "string")) return null;
		tags.push({ id: t.id, name: t.name, lifetimes: t.lifetimes as string[] });
	}
	return { confirmation: b.confirmation, tags };
}

// confirmExposure asks the user to approve the exact tags and link types the
// server reported. It resolves true only on an explicit confirm; Escape or
// cancel resolves false and the caller must not retry on its own.
let exposureDialogCount = 0;

export function confirmExposure(tags: ReadonlyArray<ExposureTag>): Promise<boolean> {
	return new Promise((resolve) => {
		const titleId = `exposure-title-${++exposureDialogCount}`;
		const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
		const overlay = document.createElement("div");
		overlay.className = "exposure-overlay";

		const dialog = document.createElement("div");
		dialog.className = "exposure-dialog";
		dialog.setAttribute("role", "dialog");
		dialog.setAttribute("aria-modal", "true");
		dialog.setAttribute("aria-labelledby", titleId);

		const heading = document.createElement("h2");
		heading.id = titleId;
		heading.className = "exposure-title";
		heading.textContent = "确认公开这篇笔记？";

		const intro = document.createElement("p");
		intro.textContent = "以下已分享的标签会把这篇文章加入公开合集，任何拿到链接的人都能查看：";

		const list = document.createElement("ul");
		list.className = "exposure-list";
		for (const tag of tags) {
			const li = document.createElement("li");
			const name = document.createElement("strong");
			name.textContent = tag.name;
			const kinds = tag.lifetimes.map((lifetime) => lifetimeLabel(lifetime) + "链接").join("、");
			li.append(name, "：" + (kinds || "公开合集"));
			list.append(li);
		}

		const warning = document.createElement("p");
		warning.className = "exposure-warning";
		warning.textContent = "链接有效期内，这篇笔记的内容（包括之后的编辑）都会公开。取消不会保存这次改动。";

		const actions = document.createElement("div");
		actions.className = "exposure-actions";
		const cancel = document.createElement("button");
		cancel.type = "button";
		cancel.className = "btn";
		cancel.dataset.exposureCancel = "";
		cancel.textContent = "取消";
		const confirm = document.createElement("button");
		confirm.type = "button";
		confirm.className = "btn btn-primary";
		confirm.dataset.exposureConfirm = "";
		confirm.textContent = "确认公开";
		actions.append(cancel, confirm);

		dialog.append(heading, intro, list, warning, actions);
		overlay.append(dialog);

		const close = (ok: boolean) => {
			document.removeEventListener("keydown", onKeyDown, true);
			overlay.remove();
			if (previousFocus && previousFocus.isConnected) previousFocus.focus();
			else if (ok) confirm.blur();
			resolve(ok);
		};
		const onKeyDown = (event: KeyboardEvent) => {
			if (event.key === "Escape") {
				event.preventDefault();
				close(false);
				return;
			}
			if (event.key === "Tab") {
				// The dialog has two focusable controls; keep Tab inside it.
				event.preventDefault();
				(document.activeElement === cancel ? confirm : cancel).focus();
			}
		};
		cancel.addEventListener("click", () => close(false));
		confirm.addEventListener("click", () => close(true));
		overlay.addEventListener("pointerdown", (event) => {
			if (event.target === overlay) close(false);
		});
		document.addEventListener("keydown", onKeyDown, true);
		document.body.append(overlay);
		confirm.focus();
	});
}
