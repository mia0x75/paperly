import { defineStore } from "pinia";
import { ref } from "vue";
import type { MeKid } from "../api/types";
import { readKidId, readKidName, readKidGrade, readKidTrack, saveKidId, saveKidName, saveKidGrade, saveKidTrack } from "../lib/kidSession";

/**
 * Reactive kid session profile (name + kid id + grade), persisted to localStorage.
 *
 * The home page learns these from /api/me, but the top bar and list/entry pages are different
 * components and need the values right away (top bar title, "only my exams" kid_id filter,
 * default grade). Storing them here keeps those in sync after a refresh.
 *
 * Pinia (not a module-level ref) so each mount gets a fresh instance and tests don't share
 * state, matching stores/kid.ts. The credential (paperly.kid_token) is not here — guards and
 * the request layer read it via the plain lib, synchronously.
 */
export const useKidSessionStore = defineStore("kidSession", () => {
  const name = ref(readKidName());
  const kidId = ref<number | null>(readKidId());
  const grade = ref(readKidGrade());
  const track = ref(readKidTrack());

  function setProfile(me: MeKid): void {
    name.value = me.name ?? "";
    grade.value = me.grade ?? 0;
    track.value = me.track ?? 0;
    // Upload watches the ID synchronously and needs the new grade immediately.
    kidId.value = me.id ?? null;
    saveKidName(name.value);
    saveKidGrade(grade.value);
    saveKidTrack(track.value);
    saveKidId(kidId.value);
  }

  return { name, kidId, grade, track, setProfile };
});
