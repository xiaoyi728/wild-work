package pool

import (
	"testing"
	"time"

	"wild-work/internal/auth"
)

// TestMarkCreditStaleKeepsValueAndIsClearedBySuccess 刷新失败必须**保留旧值**并标
// credits_stale（面板显示「待刷新」），成功写入即清除——只留旧数字会让用户把它当实时
// 余额，写 0 又会被读成「额度用光」。
func TestMarkCreditStaleKeepsValueAndIsClearedBySuccess(t *testing.T) {
	p := New(t.TempDir() + "/state.json")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditDetail("u1", 350, 0, 50, time.Time{})
	if st, _ := p.Status("u1"); st.CreditsStale {
		t.Fatal("成功写入后不应是 stale")
	}

	p.MarkCreditStale("u1")
	st, _ := p.Status("u1")
	if !st.CreditsStale {
		t.Error("MarkCreditStale 后应标记 credits_stale")
	}
	if st.Credits != 350 || st.UnusableCredits != 50 {
		t.Errorf("stale 标记不得改写旧值：credits=%d unusable=%d want 350/50", st.Credits, st.UnusableCredits)
	}

	p.SetCreditDetail("u1", 350, 0, 50, time.Time{})
	if st, _ := p.Status("u1"); st.CreditsStale {
		t.Error("再次成功写入应清除 stale")
	}
}

// TestMarkCreditStaleUnknownUIDIsNoop 未知账号不得 panic，也不得凭空建条目。
func TestMarkCreditStaleUnknownUIDIsNoop(t *testing.T) {
	p := New(t.TempDir() + "/state.json")
	p.MarkCreditStale("missing")
	if _, ok := p.Status("missing"); ok {
		t.Fatal("MarkCreditStale 不应为未知 uid 创建账号条目")
	}
}
