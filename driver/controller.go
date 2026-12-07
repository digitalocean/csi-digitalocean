/*
Copyright 2022 DigitalOcean

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/digitalocean/godo"
	"github.com/golang/protobuf/ptypes"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	_   = iota
	kiB = 1 << (10 * iota)
	miB
	giB
	tiB
)

const (
	// minimumVolumeSizeInBytes is used to validate that the user is not trying
	// to create a volume that is smaller than what we support
	minimumVolumeSizeInBytes int64 = 1 * giB

	// defaultVolumeSizeInBytes is used when the user did not provide a size or
	// the size they provided did not satisfy our requirements
	defaultVolumeSizeInBytes int64 = 16 * giB

	// createdByDO is used to tag volumes that are created by this CSI plugin
	createdByDO = "Created by DigitalOcean CSI driver"

	// doAPITimeout sets the timeout we will use when communicating with the
	// Digital Ocean API. NOTE: some queries inherit the context timeout
	doAPITimeout = 10 * time.Second

	// maxVolumesPerDropletErrorLegacyMessage is the old error message returned by
	// the DO API when the per-droplet volume limit would be exceeded.
	maxVolumesPerDropletErrorLegacyMessage = "cannot attach more than 7 volumes to a single Droplet"

	// actionStatusErrored is the DigitalOcean action status for a failed
	// action. godo exports completed and in-progress, but not errored.
	actionStatusErrored = "errored"

	// waitActionPollInterval is the default interval between successful action
	// status polls. Kept deliberately higher than 1s to reduce API pressure
	// during concurrent volume attach/detach storms.
	waitActionPollInterval = 5 * time.Second

	// waitActionBackoffBase is the initial backoff used when the API returns
	// HTTP 429 and no Retry-After header is present.
	waitActionBackoffBase = 5 * time.Second

	// waitActionBackoffMax caps exponential backoff for HTTP 429 responses.
	waitActionBackoffMax = 1 * time.Minute
)

// actionPollParams controls waitAction polling and 429 backoff. Tests pass
// shorter intervals to keep unit tests fast.
type actionPollParams struct {
	interval    time.Duration
	backoffBase time.Duration
	backoffMax  time.Duration
}

func defaultActionPollParams() actionPollParams {
	return actionPollParams{
		interval:    waitActionPollInterval,
		backoffBase: waitActionBackoffBase,
		backoffMax:  waitActionBackoffMax,
	}
}

var (
	// DO currently only support a single node to be attached to a single node
	// in read/write mode. This corresponds to `accessModes.ReadWriteOnce` in a
	// PVC resource on Kubernetes
	supportedAccessMode = &csi.VolumeCapability_AccessMode{
		Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
	}

	// errActionErrored is returned by waitAction when an action's status is
	// errored, so callers can stop polling instead of waiting out the timeout.
	errActionErrored = errors.New("action errored")
)

// CreateVolume creates a new volume from the given request. The function is
// idempotent.
func (d *Driver) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume Name must be provided")
	}

	if req.VolumeCapabilities == nil || len(req.VolumeCapabilities) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume Volume capabilities must be provided")
	}

	if violations := validateCapabilities(req.VolumeCapabilities); len(violations) > 0 {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("volume capabilities cannot be satisified: %s", strings.Join(violations, "; ")))
	}

	size, err := d.extractStorage(req.CapacityRange)
	if err != nil {
		return nil, status.Errorf(codes.OutOfRange, "invalid capacity range: %v", err)
	}

	if req.AccessibilityRequirements != nil {
		for _, t := range req.AccessibilityRequirements.Requisite {
			region, ok := t.Segments["region"]
			if !ok {
				continue // nothing to do
			}

			if region != d.region {
				return nil, status.Errorf(codes.ResourceExhausted, "volume can be only created in region: %q, got: %q", d.region, region)
			}
		}
	}

	volumeName := req.Name

	log := d.log.WithFields(logrus.Fields{
		"volume_name":             volumeName,
		"storage_size_giga_bytes": size / giB,
		"method":                  "create_volume",
		"volume_capabilities":     req.VolumeCapabilities,
	})
	log.Info("create volume called")

	// get volume first, if it's created do no thing
	volumes, _, err := d.storage.ListVolumes(ctx, &godo.ListVolumeParams{
		Region: d.region,
		Name:   volumeName,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// volume already exist, do nothing
	if len(volumes) != 0 {
		if len(volumes) > 1 {
			return nil, fmt.Errorf("fatal issue: duplicate volume %q exists", volumeName)
		}
		vol := volumes[0]

		if vol.SizeGigaBytes*giB != size {
			return nil, status.Error(codes.AlreadyExists, fmt.Sprintf("invalid option requested size: %d", size))
		}

		log.Info("volume already created")
		return &csi.CreateVolumeResponse{
			Volume: &csi.Volume{
				VolumeId:      vol.ID,
				CapacityBytes: vol.SizeGigaBytes * giB,
			},
		}, nil
	}

	volumeReq := &godo.VolumeCreateRequest{
		Region:        d.region,
		Name:          volumeName,
		Description:   createdByDO,
		SizeGigaBytes: size / giB,
	}

	if d.doTag != "" {
		volumeReq.Tags = append(volumeReq.Tags, d.doTag)
	}

	contentSource := req.GetVolumeContentSource()
	var snapshot *godo.Snapshot
	if contentSource != nil && contentSource.GetSnapshot() != nil {
		snapshotID := contentSource.GetSnapshot().GetSnapshotId()
		if snapshotID == "" {
			return nil, status.Error(codes.InvalidArgument, "snapshot ID is empty")
		}

		// check if the snapshot exist before we continue
		var resp *godo.Response
		snapshot, resp, err = d.snapshots.Get(ctx, snapshotID)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusNotFound {
				return nil, status.Errorf(codes.NotFound, "snapshot %q does not exist", snapshotID)
			}
			return nil, err
		}
		log = log.WithFields(logrus.Fields{
			"snapshot_id":              snapshotID,
			"snapshot_size_giga_bytes": snapshot.SizeGigaBytes,
		})
		log.Info("using snapshot as volume source")

		volumeReq.SnapshotID = snapshotID
	}

	log.WithField("volume_req", volumeReq).Info("creating volume")
	vol, cvResp, err := d.storage.CreateVolume(ctx, volumeReq)
	if err != nil {
		if cvResp != nil && (cvResp.StatusCode == http.StatusForbidden || cvResp.StatusCode == http.StatusTooManyRequests) && strings.Contains(err.Error(), godo.ErrVolumeCapacityLimitExceeded) {
			return nil, status.Errorf(codes.ResourceExhausted, "volume limit has been reached. Please contact support")
		}

		if cvResp != nil && cvResp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(err.Error(), "invalid size specified") {
			return nil, status.Errorf(codes.OutOfRange, "requested size exceeds maximum supported volume size: %v", err)
		}

		return nil, status.Error(codes.Internal, err.Error())
	}

	if vol.SizeGigaBytes < volumeReq.SizeGigaBytes {
		log.Info("resizing volume because its requested size is larger than the size of the backing snapshot")
		action, _, err := d.storageActions.Resize(ctx, vol.ID, int(volumeReq.SizeGigaBytes), volumeReq.Region)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "cannot resize volume %s: %s", vol.ID, err.Error())
		}
		log = log.WithFields(logrus.Fields{
			"resized_from": int(snapshot.SizeGigaBytes),
			"resized_to":   int(volumeReq.SizeGigaBytes),
		})
		if action.Status != godo.ActionCompleted {
			log = logWithAction(log, action)
			log.Info("waiting until volume is resized")
			if err := d.waitAction(ctx, log, vol.ID, action.ID); err != nil {
				return nil, status.Errorf(codes.Internal, "failed waiting on action ID %d for volume ID %s to get resized: %s", action.ID, vol.ID, err)
			}
		}
		log.Info("resize completed")
	}

	resp := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      vol.ID,
			CapacityBytes: size,
			AccessibleTopology: []*csi.Topology{
				{
					Segments: map[string]string{
						"region": d.region,
					},
				},
			},
		},
	}

	// external-provisioner expects a content source to be returned if the PVC
	// specified a data source, which corresponds to us having received a
	// content source field in the CreateVolume request.
	if volumeReq.SnapshotID != "" {
		resp.Volume.ContentSource = &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: volumeReq.SnapshotID,
				},
			},
		}
	}

	log.WithField("response", resp).Info("volume was created")
	return resp, nil
}

// DeleteVolume deletes the given volume. The function is idempotent.
func (d *Driver) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "DeleteVolume Volume ID must be provided")
	}

	log := d.log.WithFields(logrus.Fields{
		"volume_id": req.VolumeId,
		"method":    "delete_volume",
	})
	log.Info("delete volume called")

	resp, err := d.storage.DeleteVolume(ctx, req.VolumeId)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			// we assume it's deleted already for idempotency
			log.WithFields(logrus.Fields{
				"error": err,
				"resp":  resp,
			}).Warn("assuming volume is deleted because it does not exist")
			return &csi.DeleteVolumeResponse{}, nil
		}
		return nil, err
	}

	log.WithField("response", resp).Info("volume was deleted")
	return &csi.DeleteVolumeResponse{}, nil
}

// ControllerPublishVolume attaches the given volume to the node
func (d *Driver) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume Volume ID must be provided")
	}

	if req.NodeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume Node ID must be provided")
	}

	if req.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume Volume capability must be provided")
	}

	dropletID, err := strconv.Atoi(req.NodeId)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "ControllerPublishVolume Node ID %q cannot be converted to integer: %s", req.NodeId, err)
	}

	if req.Readonly {
		// TODO(arslan): we should return codes.InvalidArgument, but the CSI
		// test fails, because according to the CSI Spec, this flag cannot be
		// changed on the same volume. However we don't use this flag at all,
		// as there are no `readonly` attachable volumes.
		return nil, status.Error(codes.AlreadyExists, "read only Volumes are not supported")
	}

	log := d.log.WithFields(logrus.Fields{
		"volume_id":  req.VolumeId,
		"node_id":    req.NodeId,
		"droplet_id": dropletID,
		"method":     "controller_publish_volume",
	})
	log.Info("controller publish volume called")

	// check if volume exist before trying to attach it
	vol, resp, err := d.storage.GetVolume(ctx, req.VolumeId)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, status.Errorf(codes.NotFound, "volume %q does not exist", req.VolumeId)
		}
		return nil, err
	}

	if d.doTag != "" {
		err = d.tagVolume(ctx, vol)
		if err != nil {
			log.Errorf("error tagging volume: %s", err)
			return nil, status.Errorf(codes.Internal, "failed to tag volume: %s", err)
		}
	}

	// Legacy pre-checks, used when --attach-volume-directly is false.
	// GetVolume's droplet_ids can be stale and still list a node after
	// detach, or the previous node after a move.
	if !d.attachVolumeDirectly {
		// check if droplet exist before trying to attach the volume to the droplet
		_, resp, err = d.droplets.Get(ctx, dropletID)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusNotFound {
				return nil, status.Errorf(codes.NotFound, "droplet %d does not exist", dropletID)
			}
			return nil, err
		}

		attachedID := 0
		for _, id := range vol.DropletIDs {
			attachedID = id
			if id == dropletID {
				log.Info("volume is already attached")
				return &csi.ControllerPublishVolumeResponse{
					PublishContext: map[string]string{
						d.publishInfoVolumeName: vol.Name,
					},
				}, nil
			}
		}

		// droplet is attached to a different node, return an error
		if attachedID != 0 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"volume %q is attached to the wrong droplet (%d), detach the volume to fix it",
				req.VolumeId, attachedID)
		}
	}

	// Trust the Attach result over GetVolume's droplet_ids, which can be stale.
	action, resp, err := d.storageActions.Attach(ctx, req.VolumeId, dropletID)
	if err != nil {
		if d.attachVolumeDirectly {
			if resp != nil {
				switch resp.StatusCode {
				case http.StatusNotFound:
					return nil, status.Errorf(codes.NotFound, "failed to attach volume %q to droplet %d: %s", req.VolumeId, dropletID, err)
				case http.StatusUnprocessableEntity:
					if strings.Contains(err.Error(), godo.ErrPerDropletVolumeCountLimit) ||
						strings.Contains(err.Error(), maxVolumesPerDropletErrorLegacyMessage) {
						return nil, status.Error(codes.ResourceExhausted, err.Error())
					}
				case http.StatusConflict, http.StatusForbidden:
					return nil, status.Errorf(codes.FailedPrecondition, "failed to attach volume %q to droplet %d: %s", req.VolumeId, dropletID, err)
				}
			}
			return nil, err
		}

		// don't do anything if attached
		if resp != nil && resp.StatusCode == http.StatusUnprocessableEntity {
			if strings.Contains(err.Error(), godo.ErrVolumeAlreadyAttached) {
				log.WithFields(logrus.Fields{
					"error": err,
					"resp":  resp,
				}).Warn("assuming volume is attached because of error response")
				return &csi.ControllerPublishVolumeResponse{
					PublishContext: map[string]string{
						d.publishInfoVolumeName: vol.Name,
					},
				}, nil
			}

			if strings.Contains(err.Error(), godo.ErrDropletPendingEvent) {
				log.WithFields(logrus.Fields{
					"error": err,
					"resp":  resp,
				}).Warn("cannot attach because droplet has pending volume action")
				// sending an abort makes sure the csi-attacher retries with the next backoff tick
				return nil, status.Errorf(codes.Aborted, "cannot attach because droplet %d has pending action for volume %q", dropletID, req.VolumeId)
			}

			if strings.Contains(err.Error(), godo.ErrPerDropletVolumeCountLimit) ||
				strings.Contains(err.Error(), maxVolumesPerDropletErrorLegacyMessage) {
				return nil, status.Error(codes.ResourceExhausted, err.Error())
			}
		}
		return nil, err
	}

	if action != nil {
		log = logWithAction(log, action)
		log.Info("waiting until volume is attached")
		if err := d.waitAction(ctx, log, req.VolumeId, action.ID); err != nil {
			if errors.Is(err, errActionErrored) {
				return nil, status.Errorf(codes.FailedPrecondition, "failed waiting on action ID %d for volume ID %s to get attached: %s", action.ID, req.VolumeId, err)
			}
			return nil, status.Errorf(codes.Internal, "failed waiting on action ID %d for volume ID %s to get attached: %s", action.ID, req.VolumeId, err)
		}
	}

	log.Info("volume was attached")
	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			d.publishInfoVolumeName: vol.Name,
		},
	}, nil
}

// ControllerUnpublishVolume deattaches the given volume from the node
func (d *Driver) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerUnpublishVolume Volume ID must be provided")
	}

	dropletID, err := strconv.Atoi(req.NodeId)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "ControllerUnpublishVolume Node ID %q cannot be converted to integer: %s", req.NodeId, err)
	}

	log := d.log.WithFields(logrus.Fields{
		"volume_id":  req.VolumeId,
		"node_id":    req.NodeId,
		"droplet_id": dropletID,
		"method":     "controller_unpublish_volume",
	})
	log.Info("controller unpublish volume called")

	// check if volume exist before trying to detach it
	_, resp, err := d.storage.GetVolume(ctx, req.VolumeId)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			log.Info("assuming volume is detached because it does not exist")
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, err
	}

	// check if droplet exists before trying to detach the volume from the droplet
	_, resp, err = d.droplets.Get(ctx, dropletID)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			// volumes cannot be attached to deleted droplets
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, err
	}

	action, resp, err := d.storageActions.DetachByDropletID(ctx, req.VolumeId, dropletID)
	if err != nil {
		if resp != nil {
			if resp.StatusCode == http.StatusNotFound {
				log.WithFields(logrus.Fields{
					"error": err,
					"resp":  resp,
				}).Warn("volume is not attached to droplet")
				return &csi.ControllerUnpublishVolumeResponse{}, nil
			}

			if resp.StatusCode == http.StatusUnprocessableEntity {
				if strings.Contains(err.Error(), godo.ErrAttachmentNotFound) {
					log.WithFields(logrus.Fields{
						"error": err,
						"resp":  resp,
					}).Warn("assuming volume is detached because of error response")
					return &csi.ControllerUnpublishVolumeResponse{}, nil
				}

				if strings.Contains(err.Error(), godo.ErrDropletPendingEvent) {
					log.WithFields(logrus.Fields{
						"error": err,
						"resp":  resp,
					}).Warn("cannot detach because droplet has pending volume action")
					// sending an abort makes sure the csi-attacher retries with the next backoff tick
					return nil, status.Errorf(codes.Aborted, "cannot detach because droplet %d has pending action for volume %q", dropletID, req.VolumeId)
				}
			}
		}

		return nil, err
	}

	if action != nil {
		log = logWithAction(log, action)
		log.Info("waiting until volume is detached")
		if err := d.waitAction(ctx, log, req.VolumeId, action.ID); err != nil {
			return nil, status.Errorf(codes.Internal, "failed waiting on action ID %d for volume ID %s to get detached: %s", action.ID, req.VolumeId, err)
		}
	}

	log.Info("volume was detached")
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ValidateVolumeCapabilities checks whether the volume capabilities requested
// are supported.
func (d *Driver) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities Volume ID must be provided")
	}

	if req.VolumeCapabilities == nil {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities Volume Capabilities must be provided")
	}

	log := d.log.WithFields(logrus.Fields{
		"volume_id":              req.VolumeId,
		"volume_capabilities":    req.VolumeCapabilities,
		"supported_capabilities": supportedAccessMode,
		"method":                 "validate_volume_capabilities",
	})
	log.Info("validate volume capabilities called")

	// check if volume exist before trying to validate it it
	_, volResp, err := d.storage.GetVolume(ctx, req.VolumeId)
	if err != nil {
		if volResp != nil && volResp.StatusCode == http.StatusNotFound {
			return nil, status.Errorf(codes.NotFound, "volume %q does not exist", req.VolumeId)
		}
		return nil, err
	}

	// if it's not supported (i.e: wrong region), we shouldn't override it
	resp := &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: []*csi.VolumeCapability{
				{
					AccessMode: supportedAccessMode,
				},
			},
		},
	}

	log.WithField("confirmed", resp.Confirmed).Info("supported capabilities")
	return resp, nil
}

// ListVolumes returns a list of all requested volumes
func (d *Driver) ListVolumes(ctx context.Context, req *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	maxEntries := req.MaxEntries
	if maxEntries == 0 && d.defaultVolumesPageSize > 0 {
		maxEntries = int32(d.defaultVolumesPageSize)
	}

	log := d.log.WithFields(logrus.Fields{
		"max_entries":           req.MaxEntries,
		"effective_max_entries": maxEntries,
		"req_starting_token":    req.StartingToken,
		"method":                "list_volumes",
	})
	log.Info("list volumes called")

	var startingToken int32
	if req.StartingToken != "" {
		parsedToken, err := strconv.ParseInt(req.StartingToken, 10, 32)
		if err != nil {
			return nil, status.Errorf(codes.Aborted, "ListVolumes starting token %q is not valid: %s", req.StartingToken, err)
		}
		startingToken = int32(parsedToken)
	}

	untypedVolumes, nextToken, err := listResources(ctx, log, startingToken, maxEntries, func(ctx context.Context, listOpts *godo.ListOptions) ([]interface{}, *godo.Response, error) {
		volListOpts := &godo.ListVolumeParams{
			ListOptions: listOpts,
			Region:      d.region,
		}
		volumes, resp, err := d.storage.ListVolumes(ctx, volListOpts)
		if err != nil {
			return nil, resp, err
		}

		untypedVolumes := make([]interface{}, 0, len(volumes))
		for _, volume := range volumes {
			untypedVolumes = append(untypedVolumes, volume)
		}
		return untypedVolumes, resp, err
	})
	if err != nil {
		return nil, fmt.Errorf("ListVolumes failed to list resources: %w", err)
	}

	volumes := make([]godo.Volume, 0, len(untypedVolumes))
	for _, untypedVolume := range untypedVolumes {
		volumes = append(volumes, untypedVolume.(godo.Volume))
	}

	var entries []*csi.ListVolumesResponse_Entry
	for _, vol := range volumes {
		attachedDropletIDs := make([]string, 0, len(vol.DropletIDs))
		for _, dropletID := range vol.DropletIDs {
			attachedDropletIDs = append(attachedDropletIDs, strconv.Itoa(dropletID))
		}

		entries = append(entries, &csi.ListVolumesResponse_Entry{
			Volume: &csi.Volume{
				VolumeId:      vol.ID,
				CapacityBytes: vol.SizeGigaBytes * giB,
			},
			Status: &csi.ListVolumesResponse_VolumeStatus{
				PublishedNodeIds: attachedDropletIDs,
			},
		})
	}

	resp := &csi.ListVolumesResponse{
		Entries: entries,
	}

	if nextToken > 0 {
		resp.NextToken = strconv.FormatInt(int64(nextToken), 10)
	}

	log.WithField("num_volume_entries", len(resp.Entries)).Info("volumes listed")
	return resp, nil
}

// GetCapacity returns the capacity of the storage pool
func (d *Driver) GetCapacity(ctx context.Context, req *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	// TODO(arslan): check if we can provide this information somehow
	d.log.WithFields(logrus.Fields{
		"params": req.Parameters,
		"method": "get_capacity",
	}).Warn("get capacity is not implemented")
	return nil, status.Error(codes.Unimplemented, "")
}

// GetSnapshot returns the snapshot of the controller service
func (d *Driver) GetSnapshot(_ context.Context, _ *csi.GetSnapshotRequest) (*csi.GetSnapshotResponse, error) {
	d.log.WithFields(logrus.Fields{
		"method": "get_snapshot",
	}).Warn("get snapshot is not implemented")
	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerGetCapabilities returns the capabilities of the controller service.
func (d *Driver) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	newCap := func(cap csi.ControllerServiceCapability_RPC_Type) *csi.ControllerServiceCapability {
		return &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: cap,
				},
			},
		}
	}

	var caps []*csi.ControllerServiceCapability
	for _, cap := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES_PUBLISHED_NODES,
	} {
		caps = append(caps, newCap(cap))
	}

	resp := &csi.ControllerGetCapabilitiesResponse{
		Capabilities: caps,
	}

	d.log.WithFields(logrus.Fields{
		"response": resp,
		"method":   "controller_get_capabilities",
	}).Info("controller get capabilities called")
	return resp, nil
}

// CreateSnapshot will be called by the CO to create a new snapshot from a
// source volume on behalf of a user.
func (d *Driver) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot Name must be provided")
	}

	if req.GetSourceVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot Source Volume ID must be provided")
	}

	log := d.log.WithFields(logrus.Fields{
		"req_name":             req.GetName(),
		"req_source_volume_id": req.GetSourceVolumeId(),
		"req_parameters":       req.GetParameters(),
		"method":               "create_snapshot",
	})

	log.Info("create snapshot is called")

	// get snapshot first, if it's created do no thing

	opts := &godo.ListOptions{
		Page:    1,
		PerPage: 50,
	}
	for {
		snapshots, resp, err := d.storage.ListSnapshots(ctx, req.GetSourceVolumeId(), opts)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to list snapshots on page %d: %s", opts.Page, err)
		}

		for _, snap := range snapshots {
			if snap.Name == req.GetName() && snap.ResourceID == req.GetSourceVolumeId() {
				s, err := toCSISnapshot(&snap)
				if err != nil {
					return nil, status.Errorf(codes.Internal,
						"failed to convert DO snapshot %q to CSI snapshot: %s", snap.Name, err)
				}

				snapResp := &csi.CreateSnapshotResponse{
					Snapshot: s,
				}
				log.WithField("response", snapResp).Info("existing snapshot found")
				return snapResp, nil
			}
		}

		if resp.Links == nil || resp.Links.IsLastPage() {
			break
		}

		page, err := resp.Links.CurrentPage()
		if err != nil {
			return nil, fmt.Errorf("failed to get current page: %s", err)
		}
		opts.Page = page + 1
	}

	snapReq := &godo.SnapshotCreateRequest{
		VolumeID:    req.GetSourceVolumeId(),
		Name:        req.GetName(),
		Description: createdByDO,
	}
	if d.doTag != "" {
		snapReq.Tags = append(snapReq.Tags, d.doTag)
	}

	snap, resp, err := d.storage.CreateSnapshot(ctx, snapReq)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusConflict {
			// 409 is returned when we try to snapshot a volume with the same
			// name
			log.WithFields(logrus.Fields{
				"error":         err,
				"resp":          resp,
				"snapshot_name": req.GetName(),
			}).Warn("snapshot already exists")
			return nil, status.Errorf(codes.AlreadyExists, "snapshot with name %s already exists", req.GetName())
		}

		return nil, status.Error(codes.Internal, err.Error())
	}

	s, err := toCSISnapshot(snap)
	if err != nil {
		return nil, status.Errorf(codes.Internal,
			"couldn't convert DO snapshot to CSI snapshot: %s", err.Error())
	}

	snapResp := &csi.CreateSnapshotResponse{
		Snapshot: s,
	}
	log.WithField("response", resp).Info("snapshot created")
	return snapResp, nil
}

// DeleteSnapshot will be called by the CO to delete a snapshot.
func (d *Driver) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	log := d.log.WithFields(logrus.Fields{
		"req_snapshot_id": req.GetSnapshotId(),
		"method":          "delete_snapshot",
	})

	log.Info("delete snapshot is called")

	if req.GetSnapshotId() == "" {
		return nil, status.Error(codes.InvalidArgument, "DeleteSnapshot Snapshot ID must be provided")
	}

	resp, err := d.storage.DeleteSnapshot(ctx, req.GetSnapshotId())
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			// we assume it's deleted already for idempotency
			log.WithFields(logrus.Fields{
				"error": err,
				"resp":  resp,
			}).Warn("assuming snapshot is deleted because it does not exist")
			return &csi.DeleteSnapshotResponse{}, nil
		}
		return nil, err
	}

	log.WithField("response", resp).Info("snapshot was deleted")
	return &csi.DeleteSnapshotResponse{}, nil
}

// ListSnapshots returns the information about all snapshots on the storage
// system within the given parameters regardless of how they were created.
// ListSnapshots shold not list a snapshot that is being created but has not
// been cut successfully yet.
func (d *Driver) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	listResp := &csi.ListSnapshotsResponse{}
	log := d.log.WithFields(logrus.Fields{
		"snapshot_id":        req.SnapshotId,
		"source_volume_id":   req.SourceVolumeId,
		"max_entries":        req.MaxEntries,
		"req_starting_token": req.StartingToken,
		"method":             "list_snapshots",
	})
	log.Info("list snapshots is called")

	if req.SnapshotId != "" {
		// Fetch snapshot directly by ID.
		snapshot, resp, err := d.snapshots.Get(ctx, req.SnapshotId)
		if err != nil {
			if resp == nil || resp.StatusCode != http.StatusNotFound {
				return nil, status.Errorf(codes.Internal, "failed to get snapshot by ID %s: %s", req.SnapshotId, err)
			}
		} else {
			snap, err := toCSISnapshot(snapshot)
			if err != nil {
				return nil, status.Errorf(codes.Internal,
					"failed to convert DO snapshot to CSI snapshot: %s", err)
			}
			listResp = &csi.ListSnapshotsResponse{
				Entries: []*csi.ListSnapshotsResponse_Entry{
					{
						Snapshot: snap,
					},
				},
			}
		}
	} else {
		var startingToken int32
		if req.StartingToken != "" {
			parsedToken, err := strconv.ParseInt(req.StartingToken, 10, 32)
			if err != nil {
				return nil, status.Errorf(codes.Aborted, "ListSnapshots starting token %q is not valid: %s", req.StartingToken, err)
			}
			startingToken = int32(parsedToken)
		}

		untypedSnapshots, nextToken, err := listResources(ctx, log, startingToken, req.MaxEntries, func(ctx context.Context, listOpts *godo.ListOptions) ([]interface{}, *godo.Response, error) {
			snapshots, resp, err := d.snapshots.ListVolume(ctx, listOpts)
			if err != nil {
				return nil, resp, err
			}

			untypedSnapshots := make([]interface{}, 0, len(snapshots))
			for _, snap := range snapshots {
				untypedSnapshots = append(untypedSnapshots, snap)
			}
			return untypedSnapshots, resp, err
		})
		if err != nil {
			return nil, fmt.Errorf("ListSnapshots failed to list resources: %w", err)
		}

		snapshots := make([]godo.Snapshot, 0, len(untypedSnapshots))
		for _, untypedSnapshot := range untypedSnapshots {
			snapshots = append(snapshots, untypedSnapshot.(godo.Snapshot))
		}

		entries := make([]*csi.ListSnapshotsResponse_Entry, 0, len(snapshots))
		for _, snapshot := range snapshots {
			snap, err := toCSISnapshot(&snapshot)
			if err != nil {
				return nil, status.Errorf(codes.Internal,
					"failed to convert DO snapshot to CSI snapshot: %s", err)
			}

			entries = append(entries, &csi.ListSnapshotsResponse_Entry{
				Snapshot: snap,
			})
		}
		listResp = &csi.ListSnapshotsResponse{
			Entries: entries,
		}
		if nextToken > 0 {
			listResp.NextToken = strconv.FormatInt(int64(nextToken), 10)
		}
	}

	filterSnapshotEntriesForVolumeID(listResp, req.SourceVolumeId)

	log.WithField("response", listResp).Info("snapshots listed")
	return listResp, nil
}

// ControllerExpandVolume is called from the resizer to increase the volume size.
func (d *Driver) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	volID := req.GetVolumeId()

	if len(volID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "ControllerExpandVolume volume ID missing in request")
	}
	volume, _, err := d.storage.GetVolume(ctx, volID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ControllerExpandVolume could not retrieve existing volume: %v", err)
	}

	resizeBytes, err := d.extractStorage(req.GetCapacityRange())
	if err != nil {
		return nil, status.Errorf(codes.OutOfRange, "ControllerExpandVolume invalid capacity range: %v", err)
	}
	resizeGigaBytes := resizeBytes / giB

	log := d.log.WithFields(logrus.Fields{
		"volume_id": req.VolumeId,
		"method":    "controller_expand_volume",
	})

	log.Info("controller expand volume called")

	if resizeGigaBytes <= volume.SizeGigaBytes {
		log.WithFields(logrus.Fields{
			"current_volume_size":   volume.SizeGigaBytes,
			"requested_volume_size": resizeGigaBytes,
		}).Info("skipping volume resize because current volume size exceeds requested volume size")
		// even if the volume is resized independently from the control panel, we still need to resize the node fs when resize is requested
		// in this case, the claim capacity will be resized to the volume capacity, requested capcity will be ignored to make the PV and PVC capacities consistent
		return &csi.ControllerExpandVolumeResponse{CapacityBytes: volume.SizeGigaBytes * giB, NodeExpansionRequired: true}, nil
	}

	action, resizeResp, err := d.storageActions.Resize(ctx, req.GetVolumeId(), int(resizeGigaBytes), d.region)
	if err != nil {
		if resizeResp != nil && resizeResp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(err.Error(), "invalid size specified") {
			return nil, status.Errorf(codes.OutOfRange, "requested size exceeds maximum supported volume size: %v", err)
		}

		return nil, status.Errorf(codes.Internal, "cannot resize volume %s: %s", req.GetVolumeId(), err.Error())
	}

	log = log.WithField("new_volume_size", resizeGigaBytes)

	if action != nil {
		log = logWithAction(log, action)
		log.Info("waiting until volume is resized")
		if err := d.waitAction(ctx, log, req.VolumeId, action.ID); err != nil {
			return nil, status.Errorf(codes.Internal, "failed waiting on action ID %d for volume ID %s to get resized: %s", action.ID, req.VolumeId, err)
		}
	}

	log.Info("volume was resized")

	nodeExpansionRequired := true
	if req.GetVolumeCapability() != nil {
		if _, ok := req.GetVolumeCapability().GetAccessType().(*csi.VolumeCapability_Block); ok {
			log.Info("node expansion is not required for block volumes")
			nodeExpansionRequired = false
		}
	}

	return &csi.ControllerExpandVolumeResponse{CapacityBytes: resizeGigaBytes * giB, NodeExpansionRequired: nodeExpansionRequired}, nil
}

// ControllerGetVolume gets a specific volume.
// The call is used for the CSI health check feature
// (https://github.com/kubernetes/enhancements/pull/1077) which we do not
// support yet.
func (d *Driver) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerModifyVolume modify a specific volume.
func (d *Driver) ControllerModifyVolume(_ context.Context, _ *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// extractStorage extracts the storage size in bytes from the given capacity
// range. If the capacity range is not satisfied it returns the default volume
// size. If the capacity range is below supported size, it returns the
// minimum supported size. The maximum supported size is not validated here;
// the DigitalOcean API enforces and returns its own limit.
func (d *Driver) extractStorage(capRange *csi.CapacityRange) (int64, error) {
	if capRange == nil {
		return defaultVolumeSizeInBytes, nil
	}

	requiredBytes := capRange.GetRequiredBytes()
	requiredSet := 0 < requiredBytes
	limitBytes := capRange.GetLimitBytes()
	limitSet := 0 < limitBytes

	if !requiredSet && !limitSet {
		return defaultVolumeSizeInBytes, nil
	}

	if requiredSet && limitSet && limitBytes < requiredBytes {
		return 0, fmt.Errorf("limit (%v) can not be less than required (%v) size", formatBytes(limitBytes), formatBytes(requiredBytes))
	}

	if requiredSet && !limitSet && requiredBytes < minimumVolumeSizeInBytes {
		d.log.WithFields(logrus.Fields{
			"required_bytes":      formatBytes(requiredBytes),
			"minimum_volume_size": formatBytes(minimumVolumeSizeInBytes),
		}).Warn("requiredBytes is less than minimum volume size, setting requiredBytes default to minimumVolumeSizeBytes")
		return minimumVolumeSizeInBytes, nil
	}

	if limitSet && limitBytes < minimumVolumeSizeInBytes {
		return 0, fmt.Errorf("limit (%v) can not be less than minimum supported volume size (%v)", formatBytes(limitBytes), formatBytes(minimumVolumeSizeInBytes))
	}

	if requiredSet && limitSet && requiredBytes == limitBytes {
		return requiredBytes, nil
	}

	if requiredSet {
		return requiredBytes, nil
	}

	if limitSet {
		return limitBytes, nil
	}

	return defaultVolumeSizeInBytes, nil
}

func formatBytes(inputBytes int64) string {
	output := float64(inputBytes)
	unit := ""

	switch {
	case inputBytes >= tiB:
		output = output / tiB
		unit = "Ti"
	case inputBytes >= giB:
		output = output / giB
		unit = "Gi"
	case inputBytes >= miB:
		output = output / miB
		unit = "Mi"
	case inputBytes >= kiB:
		output = output / kiB
		unit = "Ki"
	case inputBytes == 0:
		return "0"
	}

	result := strconv.FormatFloat(output, 'f', 1, 64)
	result = strings.TrimSuffix(result, ".0")
	return result + unit
}

// waitAction waits until the given action for the volume has completed.
// It returns errActionErrored as soon as the action status is errored,
// instead of polling until the context times out.
//
// On HTTP 429 responses it honors Retry-After when present; otherwise it uses
// capped exponential backoff with jitter so concurrent volume moves do not keep
// hammering a throttled API at a fixed interval.
func (d *Driver) waitAction(ctx context.Context, log *logrus.Entry, volumeID string, actionID int) error {
	return d.waitActionWithParams(ctx, log, volumeID, actionID, defaultActionPollParams())
}

func (d *Driver) waitActionWithParams(ctx context.Context, log *logrus.Entry, volumeID string, actionID int, params actionPollParams) error {
	if params.interval <= 0 {
		params.interval = waitActionPollInterval
	}
	if params.backoffBase <= 0 {
		params.backoffBase = waitActionBackoffBase
	}
	if params.backoffMax <= 0 {
		params.backoffMax = waitActionBackoffMax
	}

	backoffAttempt := 0
	for {
		action, _, err := d.storageActions.Get(ctx, volumeID, actionID)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("failed to get action %d for volume %s: %s", actionID, volumeID, err)
			}

			delay := params.interval
			if isTooManyRequests(err) {
				delay = throttleDelay(err, backoffAttempt, params.backoffBase, params.backoffMax)
				backoffAttempt++
				log.WithError(err).WithField("retry_in", delay).Warn("rate limited getting action for volume")
			} else {
				backoffAttempt = 0
				log.WithError(err).Warn("getting action for volume")
			}

			if err := sleepContext(ctx, delay); err != nil {
				return wait.ErrWaitTimeout
			}
			continue
		}

		backoffAttempt = 0
		log = log.WithField("action_status", action.Status)

		if action.Status == godo.ActionCompleted {
			log.Info("action completed")
			return nil
		}

		// TODO: move actionStatusErrored to godo.ActionErrored
		if action.Status == actionStatusErrored {
			log.Info("action errored")
			return errActionErrored
		}

		log.Info("action is still pending")
		if err := sleepContext(ctx, params.interval); err != nil {
			return wait.ErrWaitTimeout
		}
	}
}

// sleepContext sleeps for delay or until ctx is cancelled.
func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isTooManyRequests reports whether err is a DigitalOcean API HTTP 429.
func isTooManyRequests(err error) bool {
	var errResp *godo.ErrorResponse
	return errors.As(err, &errResp) && errResp.Response != nil && errResp.Response.StatusCode == http.StatusTooManyRequests
}

// throttleDelay returns how long to wait after a rate-limited API call.
// Prefer Retry-After when the API provides it; otherwise use capped
// exponential backoff with jitter.
func throttleDelay(err error, attempt int, base, max time.Duration) time.Duration {
	var errResp *godo.ErrorResponse
	if errors.As(err, &errResp) {
		if delay, ok := parseRetryAfter(errResp.Response); ok {
			return delay
		}
	}
	return exponentialBackoffWithJitter(base, max, attempt)
}

// parseRetryAfter extracts a delay from an HTTP Retry-After header. It
// supports both delta-seconds and HTTP-date forms. A non-positive parsed
// delay is treated as zero so the caller retries promptly.
func parseRetryAfter(resp *http.Response) (time.Duration, bool) {
	if resp == nil {
		return 0, false
	}
	ra := resp.Header.Get("Retry-After")
	if ra == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(ra, 10, 64); err == nil {
		if seconds < 0 {
			return 0, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if t, err := http.ParseTime(ra); err == nil {
		delay := time.Until(t)
		if delay < 0 {
			return 0, true
		}
		return delay, true
	}
	return 0, false
}

// exponentialBackoffWithJitter returns base*2^attempt, capped at max, with
// equal jitter in [delay/2, delay].
func exponentialBackoffWithJitter(base, max time.Duration, attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	// Avoid float overflow for extreme attempt counts.
	if attempt > 30 {
		attempt = 30
	}
	delay := float64(base) * math.Pow(2, float64(attempt))
	if delay > float64(max) {
		delay = float64(max)
	}
	jittered := delay/2 + rand.Float64()*(delay/2)
	return time.Duration(jittered)
}

// logWithAction returns a log with action-specific fields populated.
func logWithAction(log *logrus.Entry, action *godo.Action) *logrus.Entry {
	log = log.WithField("action_id", action.ID)
	if action.StartedAt != nil {
		log = log.WithField("action_start_time", action.StartedAt.Time)
	}
	return log
}

type limitDetails struct {
	limit      int
	numVolumes int
}

// checkLimit checks whether the user hit their account volume limit.
func (d *Driver) checkLimit(ctx context.Context) (*limitDetails, error) {
	// only one provisioner runs, we can make sure to prevent burst creation
	d.readyMu.Lock()
	defer d.readyMu.Unlock()

	account, _, err := d.account.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get account information: %s", err)
	}

	// administrative accounts might have zero length limits, make sure to not check them
	if account.VolumeLimit == 0 {
		return nil, nil //  hail to the king!
	}

	// The API returns the limit for *all* regions, so passing the region
	// down as a parameter doesn't change the response. Nevertheless, this
	// is something we should be aware of.
	_, resp, err := d.storage.ListVolumes(ctx, &godo.ListVolumeParams{
		Region: d.region,
		ListOptions: &godo.ListOptions{
			Page:    1,
			PerPage: 1,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list volumes: %s", err)
	}

	if resp.Meta == nil {
		// This should really never happen.
		return nil, errors.New("no meta field available in list volumes response")
	}
	numVolumes := resp.Meta.Total
	if account.VolumeLimit <= numVolumes {
		return &limitDetails{
			limit:      account.VolumeLimit,
			numVolumes: numVolumes,
		}, nil
	}

	return nil, nil
}

// toCSISnapshot converts a DO Snapshot struct into a csi.Snapshot struct
func toCSISnapshot(snap *godo.Snapshot) (*csi.Snapshot, error) {
	createdAt, err := time.Parse(time.RFC3339, snap.Created)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse snapshot's created field: %s", err.Error())
	}

	tstamp, err := ptypes.TimestampProto(createdAt)
	if err != nil {
		return nil, fmt.Errorf("couldn't convert protobuf timestamp to go time.Time: %s",
			err.Error())
	}

	return &csi.Snapshot{
		SnapshotId:     snap.ID,
		SourceVolumeId: snap.ResourceID,
		SizeBytes:      int64(snap.MinDiskSize) * giB,
		CreationTime:   tstamp,
		ReadyToUse:     true,
	}, nil
}

// validateCapabilities validates the requested capabilities. It returns a list
// of violations which may be empty if no violatons were found.
func validateCapabilities(caps []*csi.VolumeCapability) []string {
	violations := sets.NewString()
	for _, cap := range caps {
		if cap.GetAccessMode().GetMode() != supportedAccessMode.GetMode() {
			violations.Insert(fmt.Sprintf("unsupported access mode %s", cap.GetAccessMode().GetMode().String()))
		}

		accessType := cap.GetAccessType()
		switch accessType.(type) {
		case *csi.VolumeCapability_Block:
		case *csi.VolumeCapability_Mount:
		default:
			violations.Insert("unsupported access type")
		}
	}

	return violations.List()
}

func (d *Driver) tagVolume(parentCtx context.Context, vol *godo.Volume) error {
	for _, tag := range vol.Tags {
		if tag == d.doTag {
			return nil
		}
	}

	tagReq := &godo.TagResourcesRequest{
		Resources: []godo.Resource{
			godo.Resource{
				ID:   vol.ID,
				Type: godo.VolumeResourceType,
			},
		},
	}

	ctx, cancel := context.WithTimeout(parentCtx, doAPITimeout)
	defer cancel()
	resp, err := d.tags.TagResources(ctx, d.doTag, tagReq)
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		// either success or irrecoverable failure
		return err
	}

	// godo.TagsService returns 404 if the tag has not yet been
	// created, if that happens we need to create the tag
	// and then retry tagging the volume resource.
	ctx, cancel = context.WithTimeout(parentCtx, doAPITimeout)
	defer cancel()
	_, _, err = d.tags.Create(ctx, &godo.TagCreateRequest{
		Name: d.doTag,
	})
	if err != nil {
		return err
	}

	ctx, cancel = context.WithTimeout(parentCtx, doAPITimeout)
	defer cancel()
	_, err = d.tags.TagResources(ctx, d.doTag, tagReq)
	return err
}

func filterSnapshotEntriesForVolumeID(listResp *csi.ListSnapshotsResponse, sourceVolumeID string) {
	if sourceVolumeID == "" {
		return
	}

	var filteredEntries []*csi.ListSnapshotsResponse_Entry
	for _, entry := range listResp.Entries {
		if entry.Snapshot.SourceVolumeId == sourceVolumeID {
			filteredEntries = append(filteredEntries, entry)
		}
	}
	listResp.Entries = filteredEntries
}
