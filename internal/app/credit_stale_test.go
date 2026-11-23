package app

import (
	"testing"

	"wild-work/internal/provider"
)

// TestCreditRefreshFailureMarksStale 刷新失败必须保留旧值并标「待刷新」，
// 恢复后的首刷成功要把标记清掉——否则面板会永远显示「待刷新」。
func TestCreditRefreshFailureMarksStale(t *testing.T) {
	up := &fakeUpstream{remain: 350}
	a, p := newTestApp(t, provider.WorkBuddyAI, up, "uid-1")

	if _, err := a.RefreshCredits("uid-1"); err != nil {
		t.Fatalf("首次刷新应成功：%v", err)
	}
	if st, _ := p.Status("uid-1"); st.Credits != 350 || st.CreditsStale {
		t.Fatalf("首刷后 credits=%d stale=%v，期望 350/false", st.Credits, st.CreditsStale)
	}

	up.failResource.Store(true)
	if _, err := a.RefreshCredits("uid-1"); err == nil {
		t.Fatal("上游 5xx 应报错（面板据此提示刷新失败），却成功了")
	}
	st, _ := p.Status("uid-1")
	if st.Credits != 350 {
		t.Errorf("刷新失败后快照被改写：credits=%d，期望保留 350（不得写 0）", st.Credits)
	}
	if !st.CreditsStale {
		t.Error("刷新失败必须标 credits_stale（面板显示「待刷新」）")
	}
	if st.Disabled || st.Cooling {
		t.Errorf("余额读取失败不得产生账号级惩罚：disabled=%v cooling=%v", st.Disabled, st.Cooling)
	}

	// 面板视图同源：旧数字保留、credits_stale=true。
	var view *AccountView
	views := a.accountViews()
	for i := range views {
		if views[i].UID == "uid-1" {
			view = &views[i]
		}
	}
	if view == nil {
		t.Fatal("账号视图缺失")
	}
	if view.Credits != 350 {
		t.Errorf("面板 credits=%d，期望保留 350（不是 0）", view.Credits)
	}
	if !view.CreditsStale {
		t.Error("面板 credits_stale 应为 true（刷新失败 ⇒ 标「待刷新」）")
	}

	// 恢复后首刷成功 → stale 标记清除（数字重新可信）。
	up.failResource.Store(false)
	if _, err := a.RefreshCredits("uid-1"); err != nil {
		t.Fatalf("恢复后刷新应成功：%v", err)
	}
	if st, _ := p.Status("uid-1"); st.CreditsStale {
		t.Error("刷新成功后 stale 标记必须清除（否则面板永远显示「待刷新」）")
	}
}
