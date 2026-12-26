package filtered_camera

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/module/trace"
	"go.viam.com/rdk/pointcloud"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/vision"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/vision/classification"
	"go.viam.com/rdk/vision/objectdetection"
	"go.viam.com/rdk/vision/viscapture"
	"go.viam.com/utils"

	imagebuffer "github.com/viam-modules/filtered_camera/image_buffer"
)

var Model = Family.WithModel("filtered-camera")

const defaultImageFreq = 1.0

type Config struct {
	// Camera is the name of the camera to grab images from. Exactly one of Camera or
	// ImageVisionService must be set.
	Camera string `json:"camera,omitempty"`
	// ImageVisionService is the name of a vision service to grab images from instead of a camera.
	// This is useful when the vision service manipulates the underlying camera image (e.g. crops,
	// blurs, or annotates it) and that manipulated image is what should be filtered and buffered.
	// Exactly one of Camera or ImageVisionService must be set.
	ImageVisionService string `json:"image_vision_service,omitempty"`
	// Deprecated: use VisionServices instead
	Vision              string
	VisionServices      []VisionServiceConfig `json:"vision_services,omitempty"`
	WindowSeconds       int                   `json:"window_seconds"`
	ImageFrequency      float64               `json:"image_frequency"`
	WindowSecondsBefore int                   `json:"window_seconds_before"`
	WindowSecondsAfter  int                   `json:"window_seconds_after"`
	CooldownSecs        int                   `json:"cooldown_s"`
	Debug               bool                  `json:"debug"`

	Classifications map[string]float64
	Objects         map[string]float64
}

type VisionServiceConfig struct {
	Vision          string             `json:"vision"`
	Objects         map[string]float64 `json:"objects,omitempty"`
	Classifications map[string]float64 `json:"classifications,omitempty"`
	Inhibit         bool               `json:"inhibit"`
}

// Validate ensures all parts of the config are valid.
func (config *VisionServiceConfig) Validate(path string) error {
	if config.Vision == "" {
		return resource.NewConfigValidationFieldRequiredError(path, "vision")
	}

	return nil
}

func (cfg *Config) Validate(path string) ([]string, []string, error) {
	if cfg.Camera == "" && cfg.ImageVisionService == "" {
		return nil, nil, utils.NewConfigValidationError(path, errors.New("must specify one of \"camera\" or \"image_vision_service\""))
	} else if cfg.Camera != "" && cfg.ImageVisionService != "" {
		return nil, nil, utils.NewConfigValidationError(path, errors.New("cannot specify both \"camera\" and \"image_vision_service\""))
	}

	if cfg.Vision == "" && cfg.VisionServices == nil {
		return nil, nil, utils.NewConfigValidationFieldRequiredError(path, "vision_services")
	} else if cfg.Vision != "" && cfg.VisionServices != nil {
		return nil, nil, utils.NewConfigValidationError(path, errors.New("cannot specify both vision and vision_services"))
	}

	if cfg.ImageFrequency < 0 {
		return nil, nil, utils.NewConfigValidationError(path, errors.New("image_frequency cannot be less than 0"))
	}

	// All window values may be zero: in that case no surrounding images are
	// buffered and only the image that triggered the filter is captured.
	if cfg.WindowSeconds < 0 || cfg.WindowSecondsBefore < 0 || cfg.WindowSecondsAfter < 0 {
		return nil, nil, utils.NewConfigValidationError(path,
			errors.New("none of window_seconds, window_seconds_after, or window_seconds_before can be negative"))
	} else if cfg.WindowSeconds > 0 && (cfg.WindowSecondsBefore > 0 || cfg.WindowSecondsAfter > 0) {
		return nil, nil, utils.NewConfigValidationError(path,
			errors.New("if window_seconds is set, window_seconds_before and window_seconds_after must not be"))
	}

	if cfg.CooldownSecs < 0 {
		return nil, nil, utils.NewConfigValidationError(path, errors.New("cooldown_s cannot be negative"))
	}

	deps := []string{}
	if cfg.Camera != "" {
		deps = append(deps, cfg.Camera)
	} else {
		deps = append(deps, cfg.ImageVisionService)
	}
	inhibitors := []string{}
	otherVisionServices := []string{}

	if cfg.Vision != "" {
		logger := logging.NewBlankLogger("deprecated")
		logger.Warnf("vision is deprecated, please use vision_services instead")
		deps = append(deps, cfg.Vision)
	} else {
		for idx, vs := range cfg.VisionServices {
			if err := vs.Validate(fmt.Sprintf("%s.%s.%d", path, "vision-service", idx)); err != nil {
				return nil, nil, err
			}
			if vs.Inhibit {
				inhibitors = append(inhibitors, vs.Vision)
			} else {
				otherVisionServices = append(otherVisionServices, vs.Vision)
			}
		}
	}

	deps = append(deps, inhibitors...)
	deps = append(deps, otherVisionServices...)

	return deps, nil, nil
}

func init() {
	resource.RegisterComponent(camera.API, Model, resource.Registration[camera.Camera, *Config]{
		Constructor: func(ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger) (camera.Camera, error) {
			newConf, err := resource.NativeConfig[*Config](conf)
			if err != nil {
				return nil, err
			}

			fc := &filteredCamera{Named: conf.ResourceName().AsNamed(), conf: newConf, logger: logger}

			if newConf.Camera != "" {
				fc.cam, err = camera.FromProvider(deps, newConf.Camera)
				if err != nil {
					return nil, err
				}
			} else {
				fc.imageVisionService, err = vision.FromProvider(deps, newConf.ImageVisionService)
				if err != nil {
					return nil, err
				}
			}

			if newConf.Vision != "" {
				fc.otherVisionServices = make([]vision.Service, 1)
				fc.otherVisionServices[0], err = vision.FromProvider(deps, newConf.Vision)
				if err != nil {
					return nil, err
				}

				if newConf.Classifications != nil {
					fc.acceptedClassifications = make(map[string]map[string]float64)
					fc.acceptedClassifications[newConf.Vision] = newConf.Classifications
				}
				if newConf.Objects != nil {
					fc.acceptedObjects = make(map[string]map[string]float64)
					fc.acceptedObjects[newConf.Vision] = newConf.Objects
				}
			} else {
				fc.inhibitors = []vision.Service{}
				fc.otherVisionServices = []vision.Service{}
				fc.inhibitedClassifications = make(map[string]map[string]float64)
				fc.acceptedClassifications = make(map[string]map[string]float64)
				fc.inhibitedObjects = make(map[string]map[string]float64)
				fc.acceptedObjects = make(map[string]map[string]float64)
				for _, vs := range newConf.VisionServices {
					visionService, err := vision.FromProvider(deps, vs.Vision)
					if err != nil {
						return nil, err
					}

					if vs.Inhibit {
						fc.inhibitors = append(fc.inhibitors, visionService)
						if vs.Classifications != nil {
							fc.inhibitedClassifications[vs.Vision] = vs.Classifications
						}
						if vs.Objects != nil {
							fc.inhibitedObjects[vs.Vision] = vs.Objects
						}
					} else {
						fc.otherVisionServices = append(fc.otherVisionServices, visionService)
						if vs.Classifications != nil {
							fc.acceptedClassifications[vs.Vision] = vs.Classifications
						}
						if vs.Objects != nil {
							fc.acceptedObjects[vs.Vision] = vs.Objects
						}
					}
				}
			}
			fc.acceptedStats.startTime = time.Now()
			fc.rejectedStats.startTime = time.Now()

			// Initialize the image buffer
			imageFreq := newConf.ImageFrequency
			if imageFreq == 0 {
				imageFreq = defaultImageFreq
			}
			fc.buf = imagebuffer.NewImageBuffer(newConf.WindowSeconds, imageFreq, newConf.WindowSecondsBefore, newConf.WindowSecondsAfter, logger, newConf.Debug, newConf.CooldownSecs)

			// Initialize background image capture worker
			fc.backgroundWorkers = utils.NewStoppableWorkerWithTicker(
				time.Duration(1000.0/imageFreq)*time.Millisecond,
				func(ctx context.Context) {
					ctx, span := trace.StartSpan(ctx, "filteredcamera::bgWorker")
					defer span.End()
					fc.captureImageInBackground(ctx)
				},
			)

			return fc, nil
		},
	})
}

type filteredCamera struct {
	resource.AlwaysRebuild
	resource.Named

	conf   *Config
	logger logging.Logger

	cam                      camera.Camera
	imageVisionService       vision.Service
	buf                      *imagebuffer.ImageBuffer
	backgroundWorkers        *utils.StoppableWorkers
	inhibitors               []vision.Service
	otherVisionServices      []vision.Service
	inhibitedClassifications map[string]map[string]float64
	acceptedClassifications  map[string]map[string]float64
	inhibitedObjects         map[string]map[string]float64
	acceptedObjects          map[string]map[string]float64
	acceptedStats            imageStats
	rejectedStats            imageStats
	// missingCapturedAtOnce keeps the warning about an unstamped source camera to one
	// line rather than one per captured frame.
	missingCapturedAtOnce sync.Once
	sourceErrors          SourceErrorTracker
}

// normalizeCapturedAt substitutes wall-clock time when the source camera left
// CapturedAt unset. A zero CapturedAt is not a usable instant: it compares equal to an
// uninitialized capture window and sorts before every buffered image, so passing it
// through leaves the buffer thinking a window is permanently open.
func (fc *filteredCamera) normalizeCapturedAt(meta resource.ResponseMetadata) resource.ResponseMetadata {
	if !meta.CapturedAt.IsZero() {
		return meta
	}
	fc.missingCapturedAtOnce.Do(func() {
		fc.logger.Warnf("camera %q returns images with no CapturedAt timestamp; falling back to this module's clock. "+
			"Capture windows and image ordering will be approximate.", fc.conf.Camera)
	})
	meta.CapturedAt = time.Now()
	return meta
}

type imageStats struct {
	// mu guards total and breakdown: the data capture path writes them while
	// DoCommand reads them.
	mu        sync.Mutex
	total     int
	breakdown map[string]int
	startTime time.Time
}

func (is *imageStats) update(visionService string) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.total++
	if is.breakdown == nil {
		is.breakdown = make(map[string]int)
	}
	if _, ok := is.breakdown[visionService]; !ok {
		is.breakdown[visionService] = 1
		return
	}
	is.breakdown[visionService]++
}

// read returns the total and a copy of the breakdown, so the DoCommand reply can be
// serialized after the lock is released.
func (is *imageStats) read() (int, map[string]int) {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.total, maps.Clone(is.breakdown)
}

func (fc *filteredCamera) formatStats() map[string]interface{} {
	stats := make(map[string]interface{})
	stats["accepted"] = make(map[string]interface{})
	stats["rejected"] = make(map[string]interface{})

	if acceptedStats, ok := stats["accepted"].(map[string]interface{}); !ok {
		fc.logger.Errorf("failed to get stats")
		return nil
	} else {
		acceptedStats["total"], acceptedStats["vision"] = fc.acceptedStats.read()
	}
	if rejectedStats, ok := stats["rejected"].(map[string]interface{}); !ok {
		fc.logger.Errorf("failed to get stats")
		return nil
	} else {
		rejectedStats["total"], rejectedStats["vision"] = fc.rejectedStats.read()
	}

	stats["start_time"] = fc.acceptedStats.startTime.Format(time.RFC1123)
	return stats
}

func (fc *filteredCamera) anyClassificationsMatch(visionService string, cs []classification.Classification, inhibit bool) (bool, []classification.Classification) {
	res := []classification.Classification{}
	for _, c := range cs {
		if fc.classificationMatches(visionService, c, inhibit) {
			res = append(res, c)
		}
	}
	return len(res) > 0, res
}

func (fc *filteredCamera) classificationMatches(visionService string, c classification.Classification, inhibit bool) bool {
	var allClassifications map[string]map[string]float64
	if inhibit {
		allClassifications = fc.inhibitedClassifications
	} else {
		allClassifications = fc.acceptedClassifications
	}

	min, has := allClassifications[visionService][c.Label()]
	if has && c.Score() > min {
		return true
	}

	min, has = allClassifications[visionService]["*"]
	if has && c.Score() > min {
		return true
	}

	return false
}

func (fc *filteredCamera) anyDetectionsMatch(visionService string, ds []objectdetection.Detection, inhibit bool) (bool, []objectdetection.Detection) {
	res := []objectdetection.Detection{}
	for _, d := range ds {
		if fc.detectionMatches(visionService, d, inhibit) {
			res = append(res, d)
		}
	}

	return len(res) > 0, res
}

func (fc *filteredCamera) detectionMatches(visionService string, d objectdetection.Detection, inhibit bool) bool {
	var allDetections map[string]map[string]float64
	if inhibit {
		allDetections = fc.inhibitedObjects
	} else {
		allDetections = fc.acceptedObjects
	}

	min, has := allDetections[visionService][d.Label()]
	if has && d.Score() > min {
		return true
	}

	min, has = allDetections[visionService]["*"]
	if has && d.Score() > min {
		return true
	}

	return false
}

func (fc *filteredCamera) Close(ctx context.Context) error {
	if fc.backgroundWorkers != nil {
		fc.backgroundWorkers.Stop()
	}
	return nil
}

func (fc *filteredCamera) captureImageInBackground(ctx context.Context) {
	images, meta, err := fc.getSourceImages(ctx, nil, nil)
	if err != nil {
		fc.logger.Debugf("Error capturing image in background: %v", err)
		return
	}
	meta = fc.normalizeCapturedAt(meta)
	fc.buf.StoreImages(images, meta, meta.CapturedAt)
}

// getSourceImages returns the base images to be filtered and buffered, pulling them either from
// the configured camera or from the configured vision service.
func (fc *filteredCamera) getSourceImages(
	ctx context.Context, filterSourceNames []string, extra map[string]interface{},
) ([]camera.NamedImage, resource.ResponseMetadata, error) {
	if fc.cam != nil {
		return fc.cam.Images(ctx, filterSourceNames, extra)
	}
	return fc.imagesFromVisionService(ctx, extra)
}

// imagesFromVisionService pulls the image from the vision service's CaptureAllFromCamera method,
// which allows vision services that manipulate the underlying camera image (e.g. crops, blurs, or
// annotates it) to be used as the image source instead of a camera.
func (fc *filteredCamera) imagesFromVisionService(
	ctx context.Context, extra map[string]interface{},
) ([]camera.NamedImage, resource.ResponseMetadata, error) {
	capture, err := fc.imageVisionService.CaptureAllFromCamera(ctx, "", viscapture.CaptureOptions{ReturnImage: true}, extra)
	if err != nil {
		return nil, resource.ResponseMetadata{}, err
	}
	if capture.Image == nil {
		return nil, resource.ResponseMetadata{}, fmt.Errorf(
			"vision service %q did not return an image", fc.imageVisionService.Name().Name)
	}
	meta := resource.ResponseMetadata{CapturedAt: time.Now()}
	return []camera.NamedImage{*capture.Image}, meta, nil
}

func (fc *filteredCamera) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	return fc.formatStats(), nil
}

func (fc *filteredCamera) Images(ctx context.Context, filterSourceNames []string, extra map[string]interface{}) ([]camera.NamedImage, resource.ResponseMetadata, error) {
	return fc.images(ctx, filterSourceNames, extra)
}

// getBufferedImages returns the whole ToSend buffer as one batch.
// if ToSend is empty, returns false
func (fc *filteredCamera) getBufferedImages() ([]camera.NamedImage, resource.ResponseMetadata, bool) {
	if allImages, batchMeta, ok := fc.buf.PopAllToSend(); ok {
		return allImages, batchMeta, true
	}
	// ToSend buffer is empty - no images to capture
	return nil, resource.ResponseMetadata{}, false
}

// images checks to see if the trigger is fulfilled or inhibited, and sets the flag to send images
// It then returns the images present in the ToSend buffer back to the client / data manager
func (fc *filteredCamera) images(ctx context.Context, filterSourceNames []string, extra map[string]interface{}) ([]camera.NamedImage, resource.ResponseMetadata, error) {
	ctx, span := trace.StartSpan(ctx, "filteredcamera::images")
	defer span.End()
	// Always call the underlying image source to get fresh images
	images, meta, err := fc.getSourceImages(ctx, filterSourceNames, extra)
	if !IsFromDataMgmt(ctx, extra) {
		return images, meta, err
	}
	if err != nil {
		// Still drain a capture window that was open when the source failed.
		if bufferedImages, bufferedMeta, ok := fc.getBufferedImages(); ok {
			return bufferedImages, bufferedMeta, nil
		}
		return nil, meta, fc.sourceErrors.NoCapture(fc.logger, err)
	}
	fc.sourceErrors.Recovered(fc.logger)
	meta = fc.normalizeCapturedAt(meta)

	// If we're still within an active capture window, skip filter checks
	if fc.buf.IsWithinCaptureWindow(meta.CapturedAt) {
		if fc.conf.Debug {
			fc.logger.Infow("Skipping filter checks",
				"method", "images",
				"capturedAt", meta.CapturedAt,
				"withinCaptureWindow", true)
		}
		if bufferedImages, bufferedMeta, ok := fc.getBufferedImages(); ok {
			return bufferedImages, bufferedMeta, nil
		}
		// If no buffered images, return current image (we're in capture mode)
		// Apply timestamp to current images for consistency
		timestampedImages := imagebuffer.TimestampImagesToNames(images, meta)
		return timestampedImages, meta, nil
	}

	// If we're in the cooldown period after a capture window, suppress new triggers
	if fc.buf.IsInCooldown(meta.CapturedAt) {
		if fc.conf.Debug {
			fc.logger.Infow("Skipping trigger checks - in cooldown period",
				"method", "images",
				"capturedAt", meta.CapturedAt,
				"inCooldown", true)
		}
		// Still return any remaining buffered images from the previous trigger
		if bufferedImages, bufferedMeta, ok := fc.getBufferedImages(); ok {
			return bufferedImages, bufferedMeta, nil
		}
		return nil, meta, data.ErrNoCaptureToStore
	}

	if fc.conf.Debug {
		fc.logger.Infow("Running filter checks",
			"method", "images",
			"capturedAt", meta.CapturedAt,
			"withinCaptureWindow", false)
	}

	// We're outside capture window, so run filter checks to potentially start a new capture
	for _, img := range images {
		// method fc.shouldSend will return true if a filter passes (and inhibit doesn't)
		shouldSend, annotations, err := fc.shouldSend(ctx, img, meta.CapturedAt)
		if err != nil {
			return nil, meta, err
		}
		img.Annotations.BoundingBoxes = annotations.BoundingBoxes
		img.Annotations.Classifications = annotations.Classifications
		if shouldSend {
			// this updates the CaptureTill time to be further in the future
			fc.buf.MarkShouldSend(meta.CapturedAt)

			fc.buf.StoreImages([]camera.NamedImage{img}, meta, meta.CapturedAt)

			if bufferedImages, bufferedMeta, ok := fc.getBufferedImages(); ok {
				return bufferedImages, bufferedMeta, nil
			}

			// Don't return the trigger image to maintain chronological order
			// Represents the edge case where triggering is happening faster than the buffer can be filled
			return nil, meta, data.ErrNoCaptureToStore
		}
	}
	// No triggers met and we're outside capture window, but check if we have buffered images from previous triggers
	if bufferedImages, bufferedMeta, ok := fc.getBufferedImages(); ok {
		return bufferedImages, bufferedMeta, nil
	}

	// ToSend buffer is empty - no images to capture
	return nil, meta, data.ErrNoCaptureToStore
}

func (fc *filteredCamera) shouldSend(ctx context.Context, namedImg camera.NamedImage, now time.Time) (bool, data.Annotations, error) {
	ctx, span := trace.StartSpan(ctx, "filteredcamera::shouldSend")
	defer span.End()

	// inhibitors are first priority
	for _, vs := range fc.inhibitors {
		if len(fc.inhibitedClassifications[vs.Name().Name]) > 0 {
			inhibitorClassificationsCtx, inhibitorClassificationsSpan := trace.StartSpan(ctx, "filteredcamera::inhibitorClassifications")
			res, err := vs.Classifications(inhibitorClassificationsCtx, &namedImg, 100, nil)
			if err != nil {
				fc.logger.Warnf("error getting inhibited classifications")
				inhibitorClassificationsSpan.RecordError(err)
				inhibitorClassificationsSpan.End()
				return false, data.Annotations{}, err
			}
			inhibitorClassificationsSpan.End()

			match, label := fc.anyClassificationsMatch(vs.Name().Name, res, true)
			if match {
				fc.logger.Debugf("rejecting image with classifications %v", res)
				fc.rejectedStats.update(label[0].Label())
				span.SetAttributes(
					attribute.String("inhibited_by_vision_service", vs.Name().Name),
					attribute.String("inhibited_label", label[0].Label()),
				)
				return false, data.Annotations{}, nil
			}
		}

		if len(fc.inhibitedObjects[vs.Name().Name]) > 0 {
			inhibitorDetectionsCtx, inhibitorDetectionsSpan := trace.StartSpan(ctx, "filteredcamera::inhibitorDetections")
			res, err := vs.Detections(inhibitorDetectionsCtx, &namedImg, nil)
			if err != nil {
				fc.logger.Warnf("error getting inhibited detections")
				inhibitorDetectionsSpan.End()
				return false, data.Annotations{}, err
			}
			inhibitorDetectionsSpan.End()

			match, label := fc.anyDetectionsMatch(vs.Name().Name, res, true)
			if match {
				fc.logger.Debugf("rejecting image with objects %v", res)
				fc.rejectedStats.update(label[0].Label())
				span.SetAttributes(
					attribute.String("inhibited_by_vision_service", vs.Name().Name),
					attribute.String("inhibited_label", label[0].Label()),
				)
				return false, data.Annotations{}, nil
			}
		}
	}

	for _, vs := range fc.otherVisionServices {
		if len(fc.acceptedClassifications[vs.Name().Name]) > 0 {
			acceptedClassificationsCtx, acceptedClassificationsSpan := trace.StartSpan(ctx, "filteredcamera::acceptedClassifications")
			res, err := vs.Classifications(acceptedClassificationsCtx, &namedImg, 100, nil)
			if err != nil {
				fc.logger.Warnf("error getting non-inhibited classifications")
				acceptedClassificationsSpan.RecordError(err)
				acceptedClassificationsSpan.End()
				return false, data.Annotations{}, err
			}
			acceptedClassificationsSpan.End()

			match, labels := fc.anyClassificationsMatch(vs.Name().Name, res, false)
			if match {
				fc.logger.Debugf("keeping image with classifications %v", res)
				for _, label := range labels {
					// Don't include labels in attributes here for now to avoid high cardinality.
					fc.acceptedStats.update(label.Label())
				}
				span.SetAttributes(
					attribute.String("accepted_by_vision_service", vs.Name().Name),
				)
				annotations := classificationToAnnotations(labels)
				return true, annotations, nil
			}
		}

		if len(fc.acceptedObjects[vs.Name().Name]) > 0 {
			acceptedDetectionsCtx, acceptedDetectionsSpan := trace.StartSpan(ctx, "filteredcamera::acceptedDetections")
			res, err := vs.Detections(acceptedDetectionsCtx, &namedImg, nil)
			if err != nil {
				fc.logger.Warnf("error getting non-inhibited detections")
				acceptedDetectionsSpan.RecordError(err)
				acceptedDetectionsSpan.End()
				return false, data.Annotations{}, err
			}
			acceptedDetectionsSpan.End()

			match, labels := fc.anyDetectionsMatch(vs.Name().Name, res, false)
			if match {
				fc.logger.Debugf("keeping image with objects %v", res)
				for _, label := range labels {
					// Don't include labels in attributes here for now to avoid high cardinality.
					fc.acceptedStats.update(label.Label())
				}
				span.SetAttributes(
					attribute.String("accepted_by_vision_service", vs.Name().Name),
				)
				annotations := detectionsToAnnotations(labels)
				return true, annotations, nil
			}
		}
	}
	if len(fc.otherVisionServices) == 0 {
		fc.acceptedStats.update("no vision services triggered")
		fc.logger.Debugf("defaulting to true")
		return true, data.Annotations{}, nil
	}
	fc.rejectedStats.update("no vision services triggered")
	fc.logger.Debugf("defaulting to false")
	return false, data.Annotations{}, nil
}

func classificationToAnnotations(cs []classification.Classification) data.Annotations {
	annotations := data.Annotations{
		Classifications: []data.Classification{},
	}
	for _, c := range cs {
		score := c.Score()
		annotations.Classifications = append(annotations.Classifications, data.Classification{
			Label:      c.Label(),
			Confidence: &score,
		})
	}
	return annotations
}

func detectionsToAnnotations(ds []objectdetection.Detection) data.Annotations {
	annotations := data.Annotations{
		BoundingBoxes: make([]data.BoundingBox, 0, len(ds)),
	}
	for _, d := range ds {
		score := d.Score()
		bbox := d.NormalizedBoundingBox()
		if len(bbox) == 4 {
			annotations.BoundingBoxes = append(annotations.BoundingBoxes, data.BoundingBox{
				Label:          d.Label(),
				Confidence:     &score,
				XMinNormalized: bbox[0],
				YMinNormalized: bbox[1],
				XMaxNormalized: bbox[2],
				YMaxNormalized: bbox[3],
			})
		}
	}
	return annotations
}

func (fc *filteredCamera) NextPointCloud(ctx context.Context, extra map[string]interface{}) (pointcloud.PointCloud, error) {
	return nil, fmt.Errorf("filteredCamera doesn't support pointclouds yet")
}

func (fc *filteredCamera) Geometries(ctx context.Context, extra map[string]interface{}) ([]spatialmath.Geometry, error) {
	return nil, errors.New("unimplemented")
}

func (fc *filteredCamera) Properties(ctx context.Context) (camera.Properties, error) {
	if fc.cam == nil {
		// Images are sourced from a vision service rather than a camera dependency, so there's no
		// underlying camera to ask for properties.
		return camera.Properties{SupportsPCD: false}, nil
	}
	p, err := fc.cam.Properties(ctx)
	if err == nil {
		p.SupportsPCD = false
	}
	return p, err
}
