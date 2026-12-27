package route

import (
	"cloner/delivery/controller"

	"github.com/gin-gonic/gin"
)

func ReplayRouter(r *gin.Engine, replayController *controller.ReplayController) {
	replayGroup := r.Group("/__cloner__")
	{
		replayGroup.GET("/info", replayController.Info)
		replayGroup.GET("/sw.js", replayController.ServiceWorker)
		replayGroup.GET("/inject.js", replayController.InjectScript)
		replayGroup.Any("/r", replayController.HandleProxy)
	}
	// Every other path belongs to the cloned site
	r.NoRoute(replayController.HandleSite)
}

// HealthRouter registers a health check endpoint
func HealthRouter(r *gin.Engine) {
	r.GET("/__cloner__/health", func(ctx *gin.Context) {
		ctx.JSON(200, gin.H{"status": "ok"})
	})
}

// NewRouter initializes the Gin engine and registers all routes
func NewRouter() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	// Cloned paths must reach the replay handler exactly as requested
	r.RedirectTrailingSlash = false
	r.RedirectFixedPath = false
	HealthRouter(r) // Register health check endpoint
	return r
}
