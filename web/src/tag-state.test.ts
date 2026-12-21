import test from "node:test";
import assert from "node:assert/strict";
import { sharedLabels, sameTagSet } from "./tag-state.ts";

test("sharedLabels lists only saved tags that are still shared", () => {
	const tags = [
		{ id: "t1", name: "工作" },
		{ id: "t2", name: "阅读" },
		{ id: "t3", name: "未加入" },
	];
	assert.deepEqual(sharedLabels(tags, ["t1", "t2"], ["t1", "t2"]), ["工作", "阅读"]);
	// The second tag's link expired or was revoked: only the first remains public.
	assert.deepEqual(sharedLabels(tags, ["t1", "t2"], ["t1"]), ["工作"]);
	// Removing the first membership leaves the second tag public.
	assert.deepEqual(sharedLabels(tags, ["t1", "t2"], ["t2"]), ["阅读"]);
	// A shared tag that is not on this note never appears.
	assert.deepEqual(sharedLabels(tags, ["t1"], ["t1", "t2"]), ["工作"]);
	assert.deepEqual(sharedLabels(tags, ["t1", "t2"], []), []);
	assert.deepEqual(sharedLabels([], ["t1"], ["t1"]), []);
});

test("sharedLabels never invents names for unknown ids", () => {
	assert.deepEqual(
		sharedLabels([{ id: "t1", name: "工作" }], ["t1", "missing"], ["t1", "missing"]),
		["工作"],
	);
});

test("sameTagSet compares membership without caring about order", () => {
	assert.equal(sameTagSet(["b", "a"], ["a", "b"]), true);
	assert.equal(sameTagSet(["a"], ["a", "b"]), false);
	assert.equal(sameTagSet([], []), true);
});
