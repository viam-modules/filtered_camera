package main

import (
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/module"
	"go.viam.com/rdk/resource"

	"github.com/viam-modules/filtered_camera"
	"github.com/viam-modules/filtered_camera/conditional_camera"
)

func main() {
	module.ModularMain(
		resource.APIModel{API: camera.API, Model: filtered_camera.Model},
		resource.APIModel{API: camera.API, Model: conditional_camera.Model},
	)
}
