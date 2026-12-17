package controller

import (
	"context"
	"strings"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
)

var _ = Describe("TaskAction condition message limit", func() {
	ctx := context.Background()

	create := func(name string) types.NamespacedName {
		nn := types.NamespacedName{Name: name, Namespace: "default"}
		Expect(k8sClient.Create(ctx, newConditionTaskAction(name, buildConditionSpecBytes(nil)))).To(Succeed())
		DeferCleanup(func() {
			ta := &flyteorgv1.TaskAction{}
			if err := k8sClient.Get(ctx, nn, ta); err == nil {
				Expect(k8sClient.Delete(ctx, ta)).To(Succeed())
			}
		})
		return nn
	}

	It("accepts a status update whose ~60 KiB message was truncated by setCondition", func() {
		nn := create("cond-msg-truncated")
		ta := &flyteorgv1.TaskAction{}
		Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())

		// A 4-byte rune straddles the cut point; the tail is ~60 KiB of multi-byte text.
		cut := maxConditionMessageBytes - len(conditionMessageTruncationMarker)
		msg := strings.Repeat("a", cut-2) + strings.Repeat("\U0001F600", 15000)
		Expect(len(msg)).To(BeNumerically(">", 60*1024))

		setCondition(ta, flyteorgv1.ConditionTypeFailed, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonPermanentFailure, msg)
		Expect(k8sClient.Status().Update(ctx, ta)).To(Succeed())

		stored := &flyteorgv1.TaskAction{}
		Expect(k8sClient.Get(ctx, nn, stored)).To(Succeed())
		cond := meta.FindStatusCondition(stored.Status.Conditions, string(flyteorgv1.ConditionTypeFailed))
		Expect(cond).NotTo(BeNil())
		Expect(len(cond.Message)).To(BeNumerically("<=", maxConditionMessageBytes))
		Expect(utf8.ValidString(cond.Message)).To(BeTrue())
		Expect(cond.Message).To(HaveSuffix(conditionMessageTruncationMarker))
	})

	// Pins maxConditionMessageBytes to the maxLength in the CRD schema.
	It("rejects a raw condition message one byte over the limit and accepts exactly the limit", func() {
		nn := create("cond-msg-crd-limit")
		ta := &flyteorgv1.TaskAction{}
		Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())

		rawCondition := func(size int) metav1.Condition {
			return metav1.Condition{
				Type:               string(flyteorgv1.ConditionTypeFailed),
				Status:             metav1.ConditionTrue,
				Reason:             string(flyteorgv1.ConditionReasonPermanentFailure),
				Message:            strings.Repeat("a", size),
				LastTransitionTime: metav1.Now(),
			}
		}

		ta.Status.Conditions = []metav1.Condition{rawCondition(maxConditionMessageBytes + 1)}
		err := k8sClient.Status().Update(ctx, ta)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("32768"))

		Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())
		ta.Status.Conditions = []metav1.Condition{rawCondition(maxConditionMessageBytes)}
		Expect(k8sClient.Status().Update(ctx, ta)).To(Succeed())
	})
})
