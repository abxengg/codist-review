package review

import (
	"strings"
	"testing"

	git "github.com/abxengg/codist-git"
	java "github.com/abxengg/codist-java"
	"github.com/abxengg/codist-review/store"
)

const inputJava = `package dev.glowmaze;

import java.awt.event.KeyEvent;

public final class Input {
    public void keyPressed(KeyEvent e) {
        String key = KeyEvent.getKeyText(e.getKeyCode());
        if (key == "P") {
            pause();
        }
        if (e.getKeyCode() == KeyEvent.VK_M) {
            mute();
        }
    }
}
`

const stateJava = `package dev.glowmaze;

public final class GameState {
    boolean muted;

    /** M mutes and unmutes. */
    public synchronized void toggleMute() {
        muted = !muted;
    }
}
`

func TestStringEqualityClaimsAreCheckedAgainstTypes(t *testing.T) {
	r := &Reviewer{}
	f := Java.Parse("Input.java", []byte(inputJava))
	ch := git.FileChange{Path: "Input.java"}
	got := r.contradict("abcdef1", ch, f, nil, []store.Finding{
		{Line: 11, Severity: "medium", Title: "Inconsistent string comparison", Detail: "The comparison for the 'M' key still uses '==', which can lead to incorrect results when comparing strings."},
		{Line: 8, Severity: "high", Title: "Strings compared with ==", Detail: "key == \"P\" compares references, not text."},
	}, nil)
	if got[0].Doubt == "" || got[0].Severity != "low" || !strings.Contains(got[0].Doubt, "checked the types") {
		t.Fatalf("two int key codes compared with == is not a string comparison: %+v", got[0])
	}
	if got[1].Doubt != "" || got[1].Severity != "high" {
		t.Fatalf("a real string comparison with == stays an alarm: %+v", got[1])
	}
}

func TestMissingClaimsLookAtTheRestOfTheCommit(t *testing.T) {
	r := &Reviewer{}
	f := Java.Parse("GameState.java", []byte(stateJava))
	ch := git.FileChange{Path: "GameState.java"}
	claim := store.Finding{Line: 8, Severity: "high", Title: "Key handling not implemented",
		Detail: "The commit adds a method to toggle mute, but handling of the 'M' key is missing."}
	other := git.FileChange{Path: "Input.java", Patch: "@@ -10,3 +10,6 @@\n         }\n+        if (e.getKeyCode() == KeyEvent.VK_M) {\n+            state.toggleMute();\n+        }\n"}
	got := r.contradict("abcdef1", ch, f, []git.FileChange{other}, []store.Finding{claim}, nil)
	if got[0].Doubt == "" || !strings.Contains(got[0].Doubt, "Input.java") {
		t.Fatalf("Input.java in the same commit calls toggleMute: %+v", got[0])
	}
	got = r.contradict("abcdef1", ch, f, nil, []store.Finding{claim}, nil)
	if got[0].Doubt != "" {
		t.Fatalf("with no other file doing it, the claim stands: %+v", got[0])
	}
	unrelated := git.FileChange{Path: "Renderer.java", Patch: "@@ -1 +1 @@\n+        draw();\n"}
	if got = r.contradict("abcdef1", ch, f, []git.FileChange{unrelated}, []store.Finding{claim}, nil); got[0].Doubt != "" {
		t.Fatalf("another file that does not use it does not count: %+v", got[0])
	}
}

func TestMemberAtAndOthersSection(t *testing.T) {
	f := Java.Parse("GameState.java", []byte(stateJava))
	if n := memberAt(f, 8); n != "toggleMute" {
		t.Fatalf("member at line 8: %q", n)
	}
	changes := []git.FileChange{{Path: "A.java", Patch: "+a"}, {Path: "B.java", Patch: "+b"}, {Path: "C.java", Status: "deleted"}}
	others := otherChanges(changes, "A.java")
	if len(others) != 1 || others[0].Path != "B.java" {
		t.Fatalf("others: %+v", others)
	}
	if s := othersSection(others); !strings.Contains(s, "### B.java") || !strings.Contains(s, "report problems only in the file under review") {
		t.Fatalf("section:\n%s", s)
	}
	if othersSection(nil) != "" {
		t.Fatal("a one-file commit adds nothing")
	}
}

// The three alarms of step 3 in the wild (2026-11-29) that another file of the same commit answers, abridged.
func TestWiderMissingClaimsFromTheWild(t *testing.T) {
	r := &Reviewer{}
	// apollo 71fd30f: the event publication moved to a new service in the same commit.
	controller := "package p;\n\npublic class NamespaceController {\n  public void deleteAppNamespace(String appId, String name) {\n    deletionService.delete(appId, name);\n  }\n}\n"
	f := Java.Parse("NamespaceController.java", []byte(controller))
	ch := git.FileChange{Path: "NamespaceController.java", Patch: "@@ -4,3 +4,3 @@\n-    publisher.publishEvent(new AppNamespaceDeletionEvent(appNamespace));\n+    deletionService.delete(appId, name);\n"}
	moved := git.FileChange{Path: "AppNamespaceDeletionService.java", Status: "added",
		Patch: "@@ -0,0 +88,3 @@\n+  void finish(AppNamespace appNamespace) {\n+    publisher.publishEvent(new AppNamespaceDeletionEvent(appNamespace));\n+  }\n"}
	claim := store.Finding{Line: 5, Severity: "high", Title: "Missing event publication breaks the fix for incomplete deletion reporting",
		Detail: "The code removes the publishing of `AppNamespaceDeletionEvent` via `publisher.publishEvent(new AppNamespaceDeletionEvent(appNamespace))`."}
	if got := r.contradict("abcdef1", ch, f, []git.FileChange{moved}, []store.Finding{claim}, nil); !strings.Contains(got[0].Doubt, "AppNamespaceDeletionService.java") {
		t.Errorf("the event is published by the new service: %+v", got[0])
	}
	// The same file in a test only does not count: a test may test what is absent.
	inTest := moved
	inTest.Path = "src/test/java/p/AppNamespaceDeletionServiceTest.java"
	if got := r.contradict("abcdef1", ch, f, []git.FileChange{inTest}, []store.Finding{claim}, nil); got[0].Doubt != "" {
		t.Errorf("a test file is no evidence: %+v", got[0])
	}

	// jedis e7c37d3: Protocol.java adds the commands; CommandObjects.java in the same commit builds them. The model
	// named a line far from the change, so the names come from the whole of a small change.
	protocol := "package p;\n\npublic final class Protocol {\n  public enum Command {\n    SADD, SREM,\n    SEXPIRE, SPEXPIRE, STTL\n  }\n}\n"
	f = Java.Parse("Protocol.java", []byte(protocol))
	ch = git.FileChange{Path: "Protocol.java", Patch: "@@ -5,2 +5,3 @@\n     SADD, SREM,\n+    SEXPIRE, SPEXPIRE, STTL\n   }\n"}
	builders := git.FileChange{Path: "CommandObjects.java",
		Patch: "@@ -10,0 +10,3 @@\n+  public final CommandObject<List<Long>> sexpire(String key, long seconds, String... members) {\n+    return new CommandObject<>(commandArguments(SEXPIRE).key(key).add(seconds), BuilderFactory.LONG_LIST);\n+  }\n"}
	claim = store.Finding{Line: 2, Severity: "high", Title: "Missing command builder implementations for new Redis 8.12 set member expiration commands",
		Detail: "The diff shows new constants in Protocol.java, but no implementation of the new command builders (e.g., SexpireCommandBuilder) or their registration in CommandObjects."}
	if got := r.contradict("abcdef1", ch, f, []git.FileChange{builders}, []store.Finding{claim}, nil); !strings.Contains(got[0].Doubt, "CommandObjects.java uses SEXPIRE") {
		t.Errorf("CommandObjects builds the new commands: %+v", got[0])
	}

	// Claims about this file's own checks and arguments are not answered by another file: on the 118 real bugs
	// "Missing argument in method call" was a real bug.
	for _, title := range []string{"Missing argument in method call causes compilation or runtime failure",
		"Missing null check on key parameter in binary multi-member sexpire method"} {
		own := store.Finding{Line: 6, Severity: "high", Title: title, Detail: "The new `sexpire` call is wrong."}
		if got := r.contradict("abcdef1", ch, f, []git.FileChange{builders}, []store.Finding{own}, nil); got[0].Doubt != "" {
			t.Errorf("%q is about this file: %+v", title, got[0])
		}
	}
}

// A claim that a new parameter breaks callers is checked against every call in the project (apollo 71fd30f:
// AdminServiceAPI.deleteAppNamespace gained the id, and its only caller passes it).
func TestNewParameterClaimsAreCheckedAgainstCallers(t *testing.T) {
	api := "package p;\n\npublic class AdminServiceAPI {\n  public void deleteAppNamespace(Env env, String appId, String name, long appNamespaceId, String operator) {\n    rest.delete(env, appId, name, appNamespaceId, operator);\n  }\n}\n"
	caller := "package p;\n\npublic class AppNamespaceDeletionService {\n  void run(Env env, AppNamespace ns, String op) {\n    // deleteAppNamespace(env) is called once per environment\n    api.deleteAppNamespace(env, ns.getAppId(), ns.getName(),\n        ns.getId(), op);\n    log(String.format(\"%s, %s\", ns.getName(), env));\n  }\n}\n"
	sources := map[string][]byte{"p/AdminServiceAPI.java": []byte(api), "p/AppNamespaceDeletionService.java": []byte(caller)}
	codeOf := func(s map[string][]byte) func() *code {
		return func() *code { return &code{sources: s, ix: java.Build(s, nil)} }
	}
	f := Java.Parse("AdminServiceAPI.java", []byte(api))
	ch := git.FileChange{Path: "AdminServiceAPI.java"}
	claim := store.Finding{Line: 4, Severity: "high", Title: "Required parameter added to existing method breaks backward compatibility for callers that do not have the ID",
		Detail: "The method `deleteAppNamespace` now has a new parameter `long appNamespaceId`. If existing callers (not shown in this diff) do not pass an ID, compilation will fail."}
	got := (&Reviewer{}).contradict("abcdef1", ch, f, nil, []store.Finding{claim}, codeOf(sources))
	if !strings.Contains(got[0].Doubt, "each of the 1 call of deleteAppNamespace") || !strings.Contains(got[0].Doubt, "AppNamespaceDeletionService.java") {
		t.Fatalf("the only caller passes all five values: %+v", got[0])
	}
	// A caller that still passes four values: the claim stands.
	old := map[string][]byte{"p/AdminServiceAPI.java": []byte(api), "p/Old.java": []byte("package p;\n\nclass Old {\n  void x() { api.deleteAppNamespace(env, a, n, op); }\n}\n")}
	if got = (&Reviewer{}).contradict("abcdef1", ch, f, nil, []store.Finding{claim}, codeOf(old)); got[0].Doubt != "" {
		t.Errorf("a caller with four values breaks: %+v", got[0])
	}
	// Nothing in the project calls it: callers outside it may exist, so the claim stands.
	alone := map[string][]byte{"p/AdminServiceAPI.java": []byte(api)}
	if got = (&Reviewer{}).contradict("abcdef1", ch, f, nil, []store.Finding{claim}, codeOf(alone)); got[0].Doubt != "" {
		t.Errorf("no callers in the project: %+v", got[0])
	}
	// A claim about the return type is not about the values callers pass (Mockito-28 of the 118 real bugs).
	ret := store.Finding{Line: 4, Severity: "high", Title: "Return type mismatch breaks interface contract and caller expectations", Detail: "Callers expect a list."}
	if got = (&Reviewer{}).contradict("abcdef1", ch, f, nil, []store.Finding{ret}, codeOf(sources)); got[0].Doubt != "" {
		t.Errorf("a return-type claim is not checked by counting values: %+v", got[0])
	}
}

func TestArity(t *testing.T) {
	for src, want := range map[string]int{
		"()":                                  0,
		"(a)":                                 1,
		"(a, b(c, d), \"x, y\", 'z')":         4,
		"(new HashMap<String, Integer>(), x)": 2,
		"(i < n, j > m)":                      2,
		"((a, b) -> a + b, list)":             2,
		"(a,\n   b)":                          2,
	} {
		if n, ok := arity(src); !ok || n != want {
			t.Errorf("arity(%q) = %d %v, want %d", src, n, ok, want)
		}
	}
	if declaration("api.") || declaration("return") || declaration("x =") || !declaration("public void") || !declaration("List<String>") {
		t.Error("declaration")
	}
}

// Paper 682b09d in the wild: the model said CraftFishHook does not validate a value, and the only line that named
// CraftFishHook in the other file was its constructor. A claim about a missing validation is about a check, and a
// declaration does nothing, so neither is answered by another file.
func TestValidationClaimsAndDeclarationsAreNoEvidence(t *testing.T) {
	r := &Reviewer{}
	api := "package p;\n\npublic interface FishHook {\n  void setMaxFishHookDistance(float maxDistance);\n}\n"
	f := Java.Parse("FishHook.java", []byte(api))
	ch := git.FileChange{Path: "FishHook.java", Patch: "@@ -3,0 +4,1 @@\n+  void setMaxFishHookDistance(float maxDistance);\n"}
	craft := git.FileChange{Path: "CraftFishHook.java",
		Patch: "@@ -20,1 +20,1 @@\n-    public CraftFishHook(CraftServer server, FishingHook entity) {\n+    public CraftFishHook(final CraftServer server, final FishingHook entity) {\n"}
	claim := store.Finding{Line: 4, Severity: "medium", Title: "Missing validation for positive distance limit in CraftFishHook",
		Detail: "However, the implementing class `CraftFishHook` does not validate this parameter. The validation logic exists in other setters (like `setMinWaitTime`) but is missing here."}
	if got := r.contradict("abcdef1", ch, f, []git.FileChange{craft}, []store.Finding{claim}, nil); got[0].Doubt != "" {
		t.Errorf("a missing validation is not answered by another file: %+v", got[0])
	}

	// Without the word "validation", the claim is a missing claim, and still the constructor is no evidence.
	claim.Title, claim.Detail = "Distance limit is not handled", "The implementing class `CraftFishHook` is missing the code for it."
	if got := r.contradict("abcdef1", ch, f, []git.FileChange{craft}, []store.Finding{claim}, nil); got[0].Doubt != "" {
		t.Errorf("a constructor declaration does nothing: %+v", got[0])
	}
	// A line that uses the name is evidence.
	craft.Patch += "+    hooks.add(new CraftFishHook(server, entity));\n"
	if got := r.contradict("abcdef1", ch, f, []git.FileChange{craft}, []store.Finding{claim}, nil); !strings.Contains(got[0].Doubt, "hooks.add") {
		t.Errorf("a line that uses CraftFishHook is evidence: %+v", got[0])
	}
}

func TestSentenceAt(t *testing.T) {
	text := "First one. The validation exists elsewhere but is missing here. Last."
	i := strings.Index(text, "is missing")
	if got := sentenceAt(text, i, i+len("is missing")); got != "The validation exists elsewhere but is missing here" {
		t.Errorf("got %q", got)
	}
	if got := sentenceAt("is missing", 0, 10); got != "is missing" {
		t.Errorf("got %q", got)
	}
}
