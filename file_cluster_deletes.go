// Whether replaced and dropped content is really deleted from each file cluster, said aloud (owner decisions 1585 and
// 1586). sidecar.yml's `format2: {purge: on, drop: on}` asks for it, and FileCluster.SettlePassed holds every DELETE back
// until the file also records, for each cluster, the storage build that passed filecluster-suite on it
// (file_clusters.<cluster>.settle_passed_build), and drops until the segment cluster's measured capacity is recorded
// (hdd_capacity_ops). That check stays; a block that is asked to delete and may not says so:
//
//	log     an error line when a cluster's reason appears or changes and each FileClusterDeletesLogInterval while it
//	        stands, and a line when it ends
//	metric  urnetwork_filecluster_deletes_withheld{cluster}, 1 while a reason stands and 0 otherwise, which the monitor
//	        warns on as evs-delete-not-allowed (SIGNALS.md §30.8)
//	command `sidecarctl evs delete-status <env>` prints each cluster's line
//
// Nothing readable is at risk meanwhile: what should have gone stays stored.

package server

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"
)

// How often a standing reason is logged again.
const FileClusterDeletesLogInterval = time.Hour

var fileClusterDeletesWithheldGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_filecluster_deletes_withheld",
	Help: "1 while sidecar.yml asks for real deletion and the cluster takes no DELETE of replaced or dropped content, since no passed build or no measured capacity is recorded for what it runs",
}, []string{"cluster"})

func init() {
	prometheus.MustRegister(fileClusterDeletesWithheldGauge)
}

// Why the cluster takes no DELETE of replaced content, or a segment cluster none of dropped content, though sidecar.yml
// asks for it: empty when nothing withholds one, or none is asked for.
func (self *FileCluster) DeletesWithheld() string {
	config := self.clusters.sidecarConfig()
	format2 := config.Format2()
	purge, drop := format2.Purge() == SidecarFormat2On, format2.Drop() == SidecarFormat2On
	if !purge && !drop {
		return ""
	}
	entry, ok := config.FileCluster(self.config.ClusterId)
	if !ok || entry.SettlePassedBuild == "" {
		return "sidecar.yml records no settle_passed_build for it: run filecluster-suite against the build it runs and record that build"
	}
	info := self.freshAdminInfo()
	switch {
	case info == nil:
		return "its admin info is unread or stale, so the build it runs is unknown"
	case len(info.Hosts) == 0 || info.PoolCount != 1:
		return fmt.Sprintf("its admin info shows %d hosts in %d pools", len(info.Hosts), info.PoolCount)
	}
	for index, host := range info.Hosts {
		if host.CommitId != entry.SettlePassedBuild {
			return fmt.Sprintf("host %d runs build %q, and sidecar.yml records %q as passed: run filecluster-suite against the new build and record it", index, host.CommitId, entry.SettlePassedBuild)
		}
	}
	if drop && self.config.Kind == FileClusterKindSegment && entry.HddCapacityOps <= 0 {
		return "sidecar.yml records no hdd_capacity_ops for it, so no drop deletes: measure it with filecluster-bench and record it"
	}
	return ""
}

// What a cluster's last report said, and when it was logged.
type fileClusterDeletesReport struct {
	why     string
	logTime time.Time
}

// Publishes and logs each cluster's reason: see the file header. Check calls it after each pass.
func (self *FileClusters) reportDeletesWithheld() {
	now := self.clock.Now()
	for clusterId, cluster := range self.clusterIdClusters {
		why := cluster.DeletesWithheld()
		withheld := 0.0
		if why != "" {
			withheld = 1
		}
		fileClusterDeletesWithheldGauge.WithLabelValues(clusterId).Set(withheld)
		last, report := func() (fileClusterDeletesReport, bool) {
			cluster.stateLock.Lock()
			defer cluster.stateLock.Unlock()
			last := cluster.deletesReport
			report := why != last.why || why != "" && FileClusterDeletesLogInterval <= now.Sub(last.logTime)
			if report {
				cluster.deletesReport = fileClusterDeletesReport{why: why, logTime: now}
			}
			return last, report
		}()
		switch {
		case !report:
		case why != "":
			glog.Errorf("[filecluster]%s DELETES NOTHING though sidecar.yml's format2 asks for it: %s\n", clusterId, why)
		case last.why != "":
			glog.Infof("[filecluster]%s deletes replaced and dropped content again\n", clusterId)
		}
	}
}

// DeletesWithheld's reason for the named cluster, or that there is none.
func (self *FileClusters) DeletesWithheld(clusterId string) string {
	cluster, ok := self.clusterIdClusters[clusterId]
	if !ok {
		return "no such cluster"
	}
	return cluster.DeletesWithheld()
}
