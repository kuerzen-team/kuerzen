package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/avast/retry-go/v4"

	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"github.com/mactavishz/kuerzen/analytics/grpc"
	"github.com/mactavishz/kuerzen/shortener/lib"
	astore "github.com/mactavishz/kuerzen/store/analytics"
	store "github.com/mactavishz/kuerzen/store/url"
	"go.uber.org/zap"
)

const (
	maxElapsedTime       = 30 * time.Second
	initialSleepInterval = 50 * time.Millisecond
	maxSleepInterval     = 5 * time.Second
	maxRetries           = 10
	SHORT_URL_LENGTH     = 8
)

type ShortenURLRequest struct {
	URL string `json:"url" validate:"required,http_url,max=1024"`
}

type ShortenURLResponse struct {
	URL     string `json:"url"`
	ShortID string `json:"short_id"`
}

type ShortenHandler struct {
	urlStore store.URLStore
	client   *grpc.AnalyticsGRPCClient
	logger   *zap.SugaredLogger
}

func NewShortenHandler(urlStore store.URLStore, client *grpc.AnalyticsGRPCClient, logger *zap.SugaredLogger) *ShortenHandler {
	return &ShortenHandler{
		urlStore: urlStore,
		client:   client,
		logger:   logger,
	}
}

func (h *ShortenHandler) HandleShortenURL(c *fiber.Ctx) error {
	req := new(ShortenURLRequest)
	evt := &astore.URLCreationEvent{
		ServiceName: "shortener",
		APIVer:      1,
		Success:     false,
		Timestamp:   time.Now(),
	}

	err := c.BodyParser(req)
	if err != nil {
		h.logger.Infow("invalid request payload", "payload", string(c.Body()))
		h.sendEvent(evt)
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"msg": "invalid request payload",
		})
	}

	evt.URL = req.URL
	validate := validator.New(validator.WithRequiredStructEnabled())
	err = validate.Struct(req)
	if err != nil {
		h.logger.Infow("invalid url", "url", req.URL)
		h.sendEvent(evt)
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"msg": "invalid url",
		})
	}

	shortURL := lib.ToShortURL(req.URL, SHORT_URL_LENGTH)

	// Create short URL with retry
	err = retry.Do(
		func() error {
			return h.urlStore.CreateShortURL(shortURL, req.URL, c.Context())
		},
		retry.Attempts(maxRetries),
		retry.Delay(initialSleepInterval),
		retry.MaxDelay(maxSleepInterval),
		retry.Context(c.Context()), // Respect the handler timeout
		retry.RetryIf(func(err error) bool {
			// Don't retry on permanent errors
			return !errors.Is(err, store.ErrDuplicateLongURL)
		}),
	)

	if err != nil {
		h.sendEvent(evt)
		if errors.Is(err, store.ErrDuplicateLongURL) {
			h.logger.Infow("long URL already exists", "url", req.URL)
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"msg": "long URL already exists",
			})
		} else {
			h.logger.Errorf("failed to create short URL: %v\n", err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"msg": "failed to create short URL",
			})
		}
	}

	evt.Success = true
	h.sendEvent(evt)
	h.logger.Infow("short URL created", "shortURL", shortURL, "longURL", req.URL)
	return c.JSON(ShortenURLResponse{
		URL:     fmt.Sprintf("%s/%s", os.Getenv("KUERZEN_HOST"), shortURL),
		ShortID: shortURL,
	})
}

func (h *ShortenHandler) sendEvent(evt *astore.URLCreationEvent) {
	// Use a background context with timeout for non-critical analytics
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	
	err := retry.Do(
		func() error {
			return h.client.SendURLCreationEvent(ctx, evt)
		},
		retry.Attempts(3), // Fewer attempts for non-critical operation
		retry.Delay(initialSleepInterval),
		retry.MaxDelay(200*time.Millisecond), // Cap delays to keep it fast
		retry.Context(ctx),
	)
	if err != nil {
		h.logger.Errorf("failed to send event: %v\n", err)
	}
}