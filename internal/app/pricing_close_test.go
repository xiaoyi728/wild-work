package app

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"wild-work/internal/auth"
	"wild-work/internal/provider"
)

// gatedPricingUpstream 把费率拉取卡在 release 上，用于把「后台费率刷新进行中」
// 这个窗口拉长到可观测。
type gatedPricingUpstream struct {
	fakeUpstream
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (g *gatedPricingUpstream) FetchModelPricing(*auth.Auth) ([]provider.ModelPricing, error) {
	g.calls.Add(1)
	if g.entered != nil {
		select {
		case g.entered <- struct{}{}:
		default:
		}
	}
	if g.release != nil {
		<-g.release
	}
	return []provider.ModelPricing{{Channel: "workbuddy", Model: "m", Rate: 1}}, nil
}

// TestPriceRefreshAfterCloseDoesNothing 关闭置位之后，晚到的费率刷新既不请求上游，
// 也不写出 pricing-cache.json——否则会与退出/测试目录清理抢文件。
func TestPriceRefreshAfterCloseDoesNothing(t *testing.T) {
	up := &gatedPricingUpstream{}
	a, _ := newTestApp(t, provider.WorkBuddyAI, up, "uid-1")
	a.Close()

	a.RefreshPricing()

	if got := up.calls.Load(); got != 0 {
		t.Errorf("Close 之后仍打了 %d 次上游费率端点", got)
	}
	if _, err := os.Stat(a.pricingFP); !os.IsNotExist(err) {
		t.Errorf("Close 之后不得写出 %s（err=%v）", a.pricingFP, err)
	}
}

// TestPriceRefreshInFlightDoesNotWriteAfterClose Close 置位时正卡在上游调用里的
// 刷新，放行后到达落盘点必须被拒——否则 Close 返回后进程/测试清理仍会看到新文件。
func TestPriceRefreshInFlightDoesNotWriteAfterClose(t *testing.T) {
	up := &gatedPricingUpstream{entered: make(chan struct{}, 1), release: make(chan struct{})}
	a, _ := newTestApp(t, provider.WorkBuddyAI, up, "uid-1")

	done := make(chan struct{})
	go func() {
		a.RefreshPricing()
		close(done)
	}()

	select {
	case <-up.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("费率刷新没有进入 FetchModelPricing（测试装置失效）")
	}

	// Close 不等费率刷新（只 waitRefresh 积分刷新），它会先返回；
	// 此时放行上游，刷新会在 Close 之后走到 savePricingCache。
	a.Close()
	close(up.release)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("放行上游后费率刷新仍未收尾")
	}

	if _, err := os.Stat(a.pricingFP); !os.IsNotExist(err) {
		t.Errorf("Close 之后不得写出 %s（err=%v）", a.pricingFP, err)
	}
}
