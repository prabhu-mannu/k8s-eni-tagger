package controller

import (
	"context"

	"k8s-eni-tagger/pkg/aws"
	enicache "k8s-eni-tagger/pkg/cache"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// CacheWarmup pre-populates the ENI cache at startup by resolving all
// annotated pod IPs in batched DescribeNetworkInterfaces calls (up to 200 IPs
// per call). This makes controller restarts cheap: N pods warm up in ~N/200
// API calls instead of N individual lookups from the per-pod reconcile path.
//
// It is registered as a manager Runnable, so it starts after the informer
// caches have synced (and after leader election when enabled). It races the
// controller's initial reconciles by design — Seed never overwrites entries
// already stored by a reconcile, and any pod not yet seeded simply falls back
// to a single-IP lookup.
type CacheWarmup struct {
	Client        client.Client
	AWSClient     aws.Client
	Cache         *enicache.ENICache
	AnnotationKey string
}

// Start implements manager.Runnable. Warmup is best-effort: errors are logged
// and swallowed so a failed warmup never takes down the manager.
func (w *CacheWarmup) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("eni-cache-warmup")

	podList := &corev1.PodList{}
	if err := w.Client.List(ctx, podList); err != nil {
		logger.Error(err, "Failed to list pods for cache warmup, skipping")
		return nil
	}

	// Collect candidate IPs. An IP claimed by two live pods is skipped: the
	// mapping is ambiguous and the reconcile path will sort it out.
	ipToUID := make(map[string]string)
	for i := range podList.Items {
		pod := &podList.Items[i]
		if _, ok := pod.Annotations[w.AnnotationKey]; !ok {
			continue
		}
		if pod.Status.PodIP == "" || pod.Spec.HostNetwork || pod.DeletionTimestamp != nil {
			continue
		}
		if _, dup := ipToUID[pod.Status.PodIP]; dup {
			delete(ipToUID, pod.Status.PodIP)
			continue
		}
		ipToUID[pod.Status.PodIP] = string(pod.UID)
	}

	if len(ipToUID) == 0 {
		logger.V(1).Info("No annotated pods with IPs found, skipping cache warmup")
		return nil
	}

	ips := make([]string, 0, len(ipToUID))
	for ip := range ipToUID {
		ips = append(ips, ip)
	}

	infos, err := w.AWSClient.GetENIInfosByIPs(ctx, ips)
	if err != nil {
		logger.Error(err, "Batched ENI lookup for cache warmup failed, cache will fill lazily")
		return nil
	}

	for ip, info := range infos {
		w.Cache.Seed(ip, ipToUID[ip], info)
	}
	logger.Info("ENI cache warmed up", "candidateIPs", len(ips), "seeded", len(infos))
	return nil
}
