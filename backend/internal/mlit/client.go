package mlit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.27.0"

	"github.com/yield-guard/backend/internal/domain"
	"github.com/yield-guard/backend/internal/telemetry"
)

const (
	mlitTracerName = "github.com/yield-guard/backend/internal/mlit"

	// 不動産情報ライブラリ API ベースURL (2024年4月〜)
	mlitBaseURL = "https://www.reinfolib.mlit.go.jp/ex-api/external"

	// エンドポイントパス
	endpointLandPrices             = "/XIT001"
	endpointMunicipalities         = "/XIT002"
	endpointStationRidership       = "/XKT015"
	endpointPopulationForecast     = "/XKT013"
	endpointLandAppraisals         = "/XCT001"
	endpointLocationOptimization   = "/XKT003"
	endpointEmbankment             = "/XKT020"
	endpointUrbanRoad              = "/XKT030"
	endpointDisasterHistory        = "/XST001"
	endpointUrbanZoning            = "/XKT001"
	endpointLiquefaction           = "/XKT025"
	endpointFloodHazard            = "/XKT026"
	endpointStormHazard            = "/XKT027"
	endpointTsunamiHazard          = "/XKT028"
	endpointLandslideHazard        = "/XKT029"

	requestTimeout = 30 * time.Second

	// リトライ設定: 国交省APIは一時的な障害が多いため指数バックオフで再試行する
	maxRetries     = 3
	retryBaseDelay = 1 * time.Second
)

// Client は国交省 不動産取引価格情報取得APIのクライアント
type Client struct {
	httpClient *http.Client
	baseURL    string
	apiKey     string
	cache      *cache
	l2         l2CacheGroup
}

// NewClient は新しい Client を返す（L2キャッシュなし）。
func NewClient(apiKey string) *Client {
	return NewClientWithFirestore(apiKey, nil)
}

// NewClientWithFirestore は Firestore L2キャッシュ付きの Client を返す。
// fs が nil の場合は L2キャッシュなしの Client を返す（NewClient と同等）。
func NewClientWithFirestore(apiKey string, fs *firestore.Client) *Client {
	return &Client{
		httpClient: &http.Client{Timeout: requestTimeout},
		baseURL:    mlitBaseURL,
		apiKey:     apiKey,
		cache:      newCache(),
		l2:         newFirestoreL2CacheGroup(fs),
	}
}

// FetchLandPrices は q の期間（両端の四半期を含む）の土地取引を返す。
// XIT001 は期間の範囲指定に対応していないため、1年ずつ取得して結合する（#966）。
// 都道府県全体は1年で数十MBになり得るので、メモリを抑えるため並列化せず順に取得する。
func (c *Client) FetchLandPrices(ctx context.Context, q LandPriceQuery) ([]domain.LandTransaction, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	result := []domain.LandTransaction{}
	for year := q.Year; year <= q.ToYear; year++ {
		transactions, err := c.fetchLandPricesYear(ctx, q.Area, q.City, year)
		if err != nil {
			return nil, fmt.Errorf("land prices for %d: %w", year, err)
		}
		for _, t := range transactions {
			if q.includes(year, t.Period) {
				result = append(result, t)
			}
		}
	}
	return result, nil
}

// prefectureWideSlot は都道府県全体の土地価格取得を同時1件に制限する。
// 東京都は1年分の JSON が約29MBあり、並行して展開すると Cloud Run のメモリ上限（512MiB）に近づくため。
var prefectureWideSlot = make(chan struct{}, 1)

// fetchLandPricesYear は1年分の土地取引価格を取得する。未公表などで該当データがない年は空を返す。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
// 一時的なネットワーク障害や 5xx レスポンスに対して指数バックオフでリトライする（ISSUE-13）。
func (c *Client) fetchLandPricesYear(ctx context.Context, area, city string, year int) ([]domain.LandTransaction, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchLandPrices")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XIT001"),
		attribute.String("mlit.query.area", area),
		attribute.String("mlit.query.city", city),
		attribute.Int("mlit.query.year", year),
	)

	key := landPriceCacheKey(area, city, year)
	if cached, ok := c.cache.landPrices.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001")))
		return cached, nil
	}

	apiURL := c.buildLandPricesURL(area, city, year)

	result, err := c.cache.landPrices.getOrFetch(key, func() ([]domain.LandTransaction, error) {
		if cached, ok := c.l2.landPrices.get(ctx, key); ok {
			span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
			telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001")))
			return cached, nil
		}
		telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001")))
		span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

		if city == "" {
			select {
			case prefectureWideSlot <- struct{}{}:
				defer func() { <-prefectureWideSlot }()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		var lastErr error
		for attempt := 0; attempt < maxRetries; attempt++ {
			if attempt > 0 {
				// 指数バックオフ: 1s, 2s, 4s ...
				delay := retryBaseDelay * time.Duration(1<<uint(attempt-1))
				select {
				case <-ctx.Done():
					return nil, fmt.Errorf("context cancelled during retry: %w", ctx.Err())
				case <-time.After(delay):
				}
			}

			start := time.Now()
			data, err := c.doRequest(ctx, apiURL)
			if errors.Is(err, ErrNotFound) {
				// 404 は「検索結果がありません」を意味する
				data, err = []domain.LandTransaction{}, nil
			}
			latencySec := time.Since(start).Seconds()
			telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
				metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001")))

			if err == nil {
				span.SetAttributes(attribute.Int("mlit.retry.count", attempt))
				c.l2.landPrices.set(ctx, key, data)
				return data, nil
			}
			lastErr = err

			// クライアントエラー (4xx) はリトライしない
			if isClientError(err) {
				return nil, err
			}
		}
		return nil, fmt.Errorf("API request failed after %d attempts: %w", maxRetries, lastErr)
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	return result, nil
}

// FetchMunicipalities は指定都道府県の市区町村一覧を取得する（XIT002）。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchMunicipalities(ctx context.Context, area string) ([]Municipality, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchMunicipalities")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XIT002"),
		attribute.String("mlit.query.area", area),
	)

	if area == "" {
		err := fmt.Errorf("area is required")
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	if cached, ok := c.cache.municipalities.get(area); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT002")))
		return cached, nil
	}

	params := url.Values{}
	params.Set("area", area)
	apiURL := c.baseURL + endpointMunicipalities + "?" + params.Encode()

	result, err := c.cache.municipalities.getOrFetch(area, func() ([]Municipality, error) {
		if cached, ok := c.l2.municipalities.get(ctx, area); ok {
			span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
			telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT002")))
			return cached, nil
		}
		telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT002")))
		span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, fmt.Errorf("request build error: %w", err)
		}
		if c.apiKey != "" {
			req.Header.Set("Ocp-Apim-Subscription-Key", c.apiKey)
		}

		start := time.Now()
		resp, err := c.httpClient.Do(req)
		latencySec := time.Since(start).Seconds()
		telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
			metric.WithAttributes(attribute.String("mlit.endpoint", "XIT002")))
		if err != nil {
			return nil, fmt.Errorf("municipalities API request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, &clientError{code: resp.StatusCode}
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("municipalities API returned status %d", resp.StatusCode)
		}

		var apiResp MunicipalityResponse
		if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
			return nil, fmt.Errorf("municipalities JSON decode error: %w", err)
		}
		if apiResp.Status != "OK" {
			return nil, fmt.Errorf("municipalities API status: %s", apiResp.Status)
		}

		span.SetAttributes(attribute.Int("mlit.retry.count", 0))
		c.l2.municipalities.set(ctx, area, apiResp.Data)
		return apiResp.Data, nil
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	return result, nil
}

// LatLngToTile は緯度経度をWebMercatorタイル座標に変換する。
func LatLngToTile(lat, lng float64, z int) (x, y int) {
	n := math.Pow(2, float64(z))
	x = int(math.Floor((lng + 180.0) / 360.0 * n))
	latRad := lat * math.Pi / 180.0
	y = int(math.Floor((1.0 - math.Log(math.Tan(latRad)+1.0/math.Cos(latRad))/math.Pi) / 2.0 * n))
	return x, y
}

// TileToLatLng returns the center lat/lng of a Web Mercator tile.
// Uses x+0.5 and y+0.5 to target the tile center, not the NW corner.
func TileToLatLng(x, y, z int) (lat, lng float64) {
	n := math.Pow(2, float64(z))
	lng = (float64(x)+0.5)/n*360.0 - 180.0
	latRad := math.Atan(math.Sinh(math.Pi * (1.0 - 2.0*(float64(y)+0.5)/n)))
	lat = latRad * 180.0 / math.Pi
	return
}

// FetchStationRidership はタイル座標で XKT015 を呼び出し駅別乗降客数を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchStationRidership(ctx context.Context, z, x, y int) ([]StationRidership, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchStationRidership")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XKT015"),
		attribute.Int("mlit.query.tile_z", z),
		attribute.Int("mlit.query.tile_x", x),
		attribute.Int("mlit.query.tile_y", y),
	)

	key := fmt.Sprintf("ridership:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.ridership.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT015")))
		return cached, nil
	}

	params := url.Values{}
	params.Set("response_format", "geojson")
	params.Set("z", strconv.Itoa(z))
	params.Set("x", strconv.Itoa(x))
	params.Set("y", strconv.Itoa(y))
	apiURL := c.baseURL + endpointStationRidership + "?" + params.Encode()

	result, err := c.cache.ridership.getOrFetch(key, func() ([]StationRidership, error) {
		if cached, ok := c.l2.ridership.get(ctx, key); ok {
			span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
			telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT015")))
			return cached, nil
		}
		telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT015")))
		span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, fmt.Errorf("request build error: %w", err)
		}
		if c.apiKey != "" {
			req.Header.Set("Ocp-Apim-Subscription-Key", c.apiKey)
		}

		start := time.Now()
		resp, err := c.httpClient.Do(req)
		latencySec := time.Since(start).Seconds()
		telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
			metric.WithAttributes(attribute.String("mlit.endpoint", "XKT015")))
		if err != nil {
			return nil, fmt.Errorf("station ridership API request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, &clientError{code: resp.StatusCode}
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("station ridership API returned status %d", resp.StatusCode)
		}

		var geoResp StationRidershipGeoJSON
		if err := json.NewDecoder(resp.Body).Decode(&geoResp); err != nil {
			return nil, fmt.Errorf("station ridership GeoJSON decode error: %w", err)
		}

		span.SetAttributes(attribute.Int("mlit.retry.count", 0))
		data := parseStationRiderships(geoResp.Features)
		c.l2.ridership.set(ctx, key, data)
		return data, nil
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	return result, nil
}

// parseStationRiderships は GeoJSON フィーチャを StationRidership スライスに変換する。
// 同一（駅名, 路線名）の重複フィーチャは乗降客数が最大のものを残す。
func parseStationRiderships(features []StationRidershipFeature) []StationRidership {
	type key struct{ station, line string }
	best := make(map[key]StationRidership, len(features))
	for _, f := range features {
		p := f.Properties.StationName
		l := f.Properties.LineName
		if p == "" {
			continue
		}
		k := key{p, l}
		s := StationRidership{
			StationName: p,
			LineName:    l,
			Passengers:  latestPassengers(f.Properties),
		}
		if prev, ok := best[k]; !ok || s.Passengers > prev.Passengers {
			best[k] = s
		}
	}
	result := make([]StationRidership, 0, len(best))
	for _, s := range best {
		result = append(result, s)
	}
	return result
}

// latestPassengers は年別乗降客数フィールドから最新の有効値（非ゼロ）を返す。
// 2023年（S12_057）から降順にスキャンし、最初に非ゼロの値を返す。全年ゼロなら 0 を返す。
func latestPassengers(p StationRidershipProperties) int {
	for _, v := range []int{p.P2023, p.P2022, p.P2021, p.P2020, p.P2019, p.P2018, p.P2017, p.P2016, p.P2015, p.P2014, p.P2013, p.P2012, p.P2011} {
		if v > 0 {
			return v
		}
	}
	return 0
}

// FetchPopulationForecast はタイル座標で XKT013 を呼び出し将来推計人口を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
// 複数メッシュヒット時は人口を合算して返す。
func (c *Client) FetchPopulationForecast(ctx context.Context, z, x, y int) ([]domain.PopulationForecastItem, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchPopulationForecast")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XKT013"),
		attribute.Int("mlit.query.tile_z", z),
		attribute.Int("mlit.query.tile_x", x),
		attribute.Int("mlit.query.tile_y", y),
	)

	key := fmt.Sprintf("population:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.population.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT013")))
		return cached, nil
	}

	params := url.Values{}
	params.Set("response_format", "geojson")
	params.Set("z", strconv.Itoa(z))
	params.Set("x", strconv.Itoa(x))
	params.Set("y", strconv.Itoa(y))
	apiURL := c.baseURL + endpointPopulationForecast + "?" + params.Encode()

	result, err := c.cache.population.getOrFetch(key, func() ([]domain.PopulationForecastItem, error) {
		if cached, ok := c.l2.population.get(ctx, key); ok {
			span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
			telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT013")))
			return cached, nil
		}
		telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT013")))
		span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, fmt.Errorf("request build error: %w", err)
		}
		if c.apiKey != "" {
			req.Header.Set("Ocp-Apim-Subscription-Key", c.apiKey)
		}

		start := time.Now()
		resp, err := c.httpClient.Do(req)
		latencySec := time.Since(start).Seconds()
		telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
			metric.WithAttributes(attribute.String("mlit.endpoint", "XKT013")))
		if err != nil {
			return nil, fmt.Errorf("population forecast API request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, &clientError{code: resp.StatusCode}
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("population forecast API returned status %d", resp.StatusCode)
		}

		var geoResp PopulationForecastGeoJSON
		if err := json.NewDecoder(resp.Body).Decode(&geoResp); err != nil {
			return nil, fmt.Errorf("population forecast GeoJSON decode error: %w", err)
		}

		span.SetAttributes(attribute.Int("mlit.retry.count", 0))
		data := parsePopulationForecasts(geoResp.Features)
		c.l2.population.set(ctx, key, data)
		return data, nil
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	return result, nil
}

// parsePopulationForecasts は GeoJSON フィーチャを年別人口スライスに変換する。
// フィーチャが0件（タイル外・海上等）の場合は nil を返す。
// 複数メッシュの人口は合算する。
func parsePopulationForecasts(features []PopulationForecastFeature) []domain.PopulationForecastItem {
	if len(features) == 0 {
		return nil
	}
	type yearPop struct {
		year int
		pop  float64
	}
	totals := []yearPop{
		{2020, 0}, {2025, 0}, {2030, 0}, {2035, 0}, {2040, 0}, {2045, 0}, {2050, 0},
	}
	for _, f := range features {
		p := f.Properties
		totals[0].pop += p.PTN2020
		totals[1].pop += p.PTN2025
		totals[2].pop += p.PTN2030
		totals[3].pop += p.PTN2035
		totals[4].pop += p.PTN2040
		totals[5].pop += p.PTN2045
		totals[6].pop += p.PTN2050
	}
	result := make([]domain.PopulationForecastItem, 0, len(totals))
	for _, t := range totals {
		result = append(result, domain.PopulationForecastItem{Year: t.year, Pop: t.pop})
	}
	return result
}

// FetchLandAppraisals は XCT001 を呼び出し地価公示情報を取得する。
// city が指定された場合は都道府県コード+市区町村コードで絞り込む（クライアントサイドフィルタリング）。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
// 一時的なネットワーク障害や 5xx レスポンスに対して指数バックオフでリトライする。
func (c *Client) FetchLandAppraisals(ctx context.Context, area, city string, year int, division string) ([]domain.LandAppraisalItem, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchLandAppraisals")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XCT001"),
		attribute.String("mlit.query.area", area),
		attribute.Int("mlit.query.year", year),
	)

	key := fmt.Sprintf("appraisals:%s:%s:%d:%s", area, city, year, division)
	if cached, ok := c.cache.appraisals.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XCT001")))
		return cached, nil
	}

	params := url.Values{}
	params.Set("area", area)
	params.Set("year", strconv.Itoa(year))
	params.Set("division", division)
	apiURL := c.baseURL + endpointLandAppraisals + "?" + params.Encode()

	result, err := c.cache.appraisals.getOrFetch(key, func() ([]domain.LandAppraisalItem, error) {
		if cached, ok := c.l2.appraisals.get(ctx, key); ok {
			span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
			telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XCT001")))
			return cached, nil
		}
		telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XCT001")))
		span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

		var lastErr error
		for attempt := 0; attempt < maxRetries; attempt++ {
			if attempt > 0 {
				delay := retryBaseDelay * time.Duration(1<<uint(attempt-1))
				select {
				case <-ctx.Done():
					return nil, fmt.Errorf("context cancelled during retry: %w", ctx.Err())
				case <-time.After(delay):
				}
			}

			start := time.Now()
			data, err := c.doAppraisalsRequest(ctx, apiURL, area, city)
			latencySec := time.Since(start).Seconds()
			telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
				metric.WithAttributes(attribute.String("mlit.endpoint", "XCT001")))

			if err == nil {
				span.SetAttributes(attribute.Int("mlit.retry.count", attempt))
				c.l2.appraisals.set(ctx, key, data)
				return data, nil
			}
			lastErr = err
			if isClientError(err) {
				return nil, err
			}
		}
		return nil, fmt.Errorf("land appraisals API request failed after %d attempts: %w", maxRetries, lastErr)
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	return result, nil
}

// doAppraisalsRequest は単一の XCT001 HTTPリクエストを実行してパースする。
func (c *Client) doAppraisalsRequest(ctx context.Context, apiURL, area, city string) ([]domain.LandAppraisalItem, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("request build error: %w", err)
	}
	if c.apiKey != "" {
		req.Header.Set("Ocp-Apim-Subscription-Key", c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("land appraisals API request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return nil, &clientError{code: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("land appraisals API returned status %d", resp.StatusCode)
	}

	var apiResp LandAppraisalResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("land appraisals JSON decode error: %w", err)
	}
	if apiResp.Status != "OK" {
		return nil, fmt.Errorf("land appraisals API status: %s", apiResp.Status)
	}

	return parseLandAppraisals(apiResp.Data, area, city), nil
}

// parseLandAppraisals は XCT001 レスポンスを domain.LandAppraisalItem スライスに変換する。
// city が指定された場合は都道府県コード+市区町村コードの一致するレコードのみを返す。
func parseLandAppraisals(raw []LandAppraisalRaw, prefArea, city string) []domain.LandAppraisalItem {
	result := make([]domain.LandAppraisalItem, 0, len(raw))
	for _, r := range raw {
		// city フィルタ: "13101" のような5桁コードを prefCode+cityCode と照合
		if city != "" && (r.PrefCode+r.CityCode) != city {
			continue
		}

		year, _ := strconv.Atoi(r.Year)
		pricePerSqm := parseFloat(r.PricePerSqm)
		if pricePerSqm == 0 {
			pricePerSqm = parseFloat(r.AnnouncedPrice)
		}
		if pricePerSqm == 0 {
			continue
		}

		// 変動率は百分率文字列（例: "3.5" → 3.5%）→ 小数に変換
		changeRate := parseFloat(r.ChangeRate) / 100

		result = append(result, domain.LandAppraisalItem{
			Year:        year,
			PricePerSqm: pricePerSqm,
			ChangeRate:  changeRate,
			District:    r.DistrictName,
		})
	}
	return result
}

// doRequest は単一のHTTPリクエストを実行し、レスポンスをパースして返す
func (c *Client) doRequest(ctx context.Context, apiURL string) ([]domain.LandTransaction, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("request build error: %w", err)
	}

	// 不動産情報ライブラリ API は Ocp-Apim-Subscription-Key ヘッダーによる認証が必要
	if c.apiKey != "" {
		req.Header.Set("Ocp-Apim-Subscription-Key", c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("API request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusOK {
		var apiResp APIResponse
		if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
			return nil, fmt.Errorf("JSON decode error: %w", err)
		}
		if apiResp.Status != "OK" {
			return nil, fmt.Errorf("API status: %s", apiResp.Status)
		}
		return parseTransactions(apiResp.Data), nil
	}

	// 4xx はクライアントエラーとしてマーク（リトライ不要）
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return nil, &clientError{code: resp.StatusCode}
	}
	return nil, fmt.Errorf("API returned status %d", resp.StatusCode)
}

// ErrNotFound は国交省APIが 404 を返したこと（該当データなし・未公表）を示す
var ErrNotFound = errors.New("MLIT API: not found")

// clientError は 4xx クライアントエラーを表す（リトライ不要を示す）
type clientError struct{ code int }

func (e *clientError) Error() string { return fmt.Sprintf("client error: HTTP %d", e.code) }

// Is は 404 を errors.Is(err, ErrNotFound) で判定できるようにする
func (e *clientError) Is(target error) bool {
	return target == ErrNotFound && e.code == http.StatusNotFound
}

// isClientError は err が clientError かどうかを判定する
func isClientError(err error) bool {
	_, ok := err.(*clientError)
	return ok
}

// buildLandPricesURL は XIT001 の1年分のクエリURLを生成する
func (c *Client) buildLandPricesURL(area, city string, year int) string {
	params := url.Values{}
	params.Set("area", area)
	params.Set("year", strconv.Itoa(year))
	// 取引価格情報（01）を取得
	params.Set("priceClassification", "01")
	if city != "" {
		params.Set("city", city)
	}
	return c.baseURL + endpointLandPrices + "?" + params.Encode()
}

// parseTransactions はAPIレスポンスを domain.LandTransaction スライスに変換する
// 土地(宅地)のみを対象とし、坪単価を算出する
func parseTransactions(raw []Transaction) []domain.LandTransaction {
	result := make([]domain.LandTransaction, 0, len(raw))
	for _, t := range raw {
		if !isLandType(t.Type) {
			continue
		}

		tradePrice := parseFloat(t.TradePrice)
		areaSqm := parseFloat(t.Area)
		pricePerSqm := parseFloat(t.PricePerUnit)

		// 単価が取れない場合は総額と面積から算出
		if pricePerSqm == 0 && areaSqm > 0 && tradePrice > 0 {
			pricePerSqm = tradePrice / areaSqm
		}

		pricePerTsubo := pricePerSqm * domain.SqmPerTsubo // 円/m² → 円/坪

		result = append(result, domain.LandTransaction{
			Period:           t.Period,
			District:         t.DistrictName,
			TradePrice:       tradePrice,
			Area:             areaSqm,
			PricePerSqm:      pricePerSqm,
			PricePerTsubo:    pricePerTsubo,
			CityPlanning:     t.CityPlanning,
			BuildingCoverage: t.BuildingCoverage,
			FloorAreaRatio:   t.FloorAreaRatio,
			BuildingYear:     parseJapaneseYear(t.BuildingYear),
			StationMinutes:   int(parseFloat(t.TimeToNearestStation)),
		})
	}
	return result
}

// parseJapaneseYear は国交省APIの建築年文字列を西暦年に変換する
// 例: "昭和63年" → 1988, "平成15年" → 2003, "令和5年" → 2023
func parseJapaneseYear(s string) int {
	s = strings.TrimSpace(s)
	if s == "" || s == "－" {
		return 0
	}

	eraMap := []struct {
		prefix string
		base   int
	}{
		{"令和", 2018},
		{"平成", 1988},
		{"昭和", 1925},
		{"大正", 1911},
		{"明治", 1867},
	}

	for _, e := range eraMap {
		if strings.HasPrefix(s, e.prefix) {
			numStr := strings.TrimPrefix(s, e.prefix)
			numStr = strings.TrimSuffix(numStr, "年")
			numStr = strings.TrimSpace(numStr)
			n, err := strconv.Atoi(numStr)
			if err != nil || n <= 0 {
				return 0
			}
			return e.base + n
		}
	}

	// 西暦形式 ("2023年" or "2023")
	numStr := strings.TrimSuffix(s, "年")
	n, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil || n < 1900 || n > 2100 {
		return 0
	}
	return n
}

// fetchTileGeoJSON は共通タイル GeoJSON 取得ヘルパー
func (c *Client) fetchTileGeoJSON(ctx context.Context, endpoint string, z, x, y int, out interface{}) error {
	params := url.Values{}
	params.Set("response_format", "geojson")
	params.Set("z", strconv.Itoa(z))
	params.Set("x", strconv.Itoa(x))
	params.Set("y", strconv.Itoa(y))
	apiURL := c.baseURL + endpoint + "?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return fmt.Errorf("request build error: %w", err)
	}
	if c.apiKey != "" {
		req.Header.Set("Ocp-Apim-Subscription-Key", c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s API request failed: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return &clientError{code: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s API returned status %d", endpoint, resp.StatusCode)
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s GeoJSON decode error: %w", endpoint, err)
	}
	return nil
}

// FetchLocationOptimization はタイル座標で XKT003 を呼び出し立地適正化計画区域情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchLocationOptimization(ctx context.Context, z, x, y int) ([]domain.LocationOptimizationItem, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchLocationOptimization")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XKT003"),
		attribute.Int("mlit.query.tile_z", z),
		attribute.Int("mlit.query.tile_x", x),
		attribute.Int("mlit.query.tile_y", y),
	)

	key := fmt.Sprintf("location_optimization:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.locationOptimization.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT003")))
		return cached, nil
	}
	if cached, ok := c.l2.locationOpt.get(ctx, key); ok {
		c.cache.locationOptimization.set(key, cached)
		return cached, nil
	}
	telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT003")))
	span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

	start := time.Now()
	var geoResp LocationOptimizationGeoJSON
	err := c.fetchTileGeoJSON(ctx, endpointLocationOptimization, z, x, y, &geoResp)
	latencySec := time.Since(start).Seconds()
	telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
		metric.WithAttributes(attribute.String("mlit.endpoint", "XKT003")))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	result := make([]domain.LocationOptimizationItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.LocationOptimizationItem{KubunNameJa: f.Properties.KubunNameJa})
	}
	span.SetAttributes(attribute.Int("mlit.retry.count", 0))
	c.l2.locationOpt.set(ctx, key, result)
	c.cache.locationOptimization.set(key, result)
	return result, nil
}

// FetchEmbankment はタイル座標で XKT020 を呼び出し大規模盛土造成地情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchEmbankment(ctx context.Context, z, x, y int) ([]domain.EmbankmentItem, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchEmbankment")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XKT020"),
		attribute.Int("mlit.query.tile_z", z),
		attribute.Int("mlit.query.tile_x", x),
		attribute.Int("mlit.query.tile_y", y),
	)

	key := fmt.Sprintf("embankment:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.embankment.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT020")))
		return cached, nil
	}
	if cached, ok := c.l2.embankment.get(ctx, key); ok {
		c.cache.embankment.set(key, cached)
		return cached, nil
	}
	telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT020")))
	span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

	start := time.Now()
	var geoResp EmbankmentGeoJSON
	err := c.fetchTileGeoJSON(ctx, endpointEmbankment, z, x, y, &geoResp)
	latencySec := time.Since(start).Seconds()
	telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
		metric.WithAttributes(attribute.String("mlit.endpoint", "XKT020")))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	result := make([]domain.EmbankmentItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.EmbankmentItem{Classification: f.Properties.EmbankmentClassification})
	}
	span.SetAttributes(attribute.Int("mlit.retry.count", 0))
	c.l2.embankment.set(ctx, key, result)
	c.cache.embankment.set(key, result)
	return result, nil
}

// FetchUrbanRoad はタイル座標で XKT030 を呼び出し都市計画道路情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchUrbanRoad(ctx context.Context, z, x, y int) ([]domain.UrbanRoadItem, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchUrbanRoad")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XKT030"),
		attribute.Int("mlit.query.tile_z", z),
		attribute.Int("mlit.query.tile_x", x),
		attribute.Int("mlit.query.tile_y", y),
	)

	key := fmt.Sprintf("urban_road:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.urbanRoad.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT030")))
		return cached, nil
	}
	if cached, ok := c.l2.urbanRoad.get(ctx, key); ok {
		c.cache.urbanRoad.set(key, cached)
		return cached, nil
	}
	telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XKT030")))
	span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

	start := time.Now()
	var geoResp UrbanRoadGeoJSON
	err := c.fetchTileGeoJSON(ctx, endpointUrbanRoad, z, x, y, &geoResp)
	latencySec := time.Since(start).Seconds()
	telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
		metric.WithAttributes(attribute.String("mlit.endpoint", "XKT030")))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	result := make([]domain.UrbanRoadItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.UrbanRoadItem{
			PlanningRoadJa: f.Properties.PlanningRoadJa,
			KubunID:        f.Properties.KubunID,
		})
	}
	span.SetAttributes(attribute.Int("mlit.retry.count", 0))
	c.l2.urbanRoad.set(ctx, key, result)
	c.cache.urbanRoad.set(key, result)
	return result, nil
}

// FetchDisasterHistory はタイル座標で XST001 を呼び出し災害履歴情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchDisasterHistory(ctx context.Context, z, x, y int) ([]domain.DisasterHistoryItem, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchDisasterHistory")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XST001"),
		attribute.Int("mlit.query.tile_z", z),
		attribute.Int("mlit.query.tile_x", x),
		attribute.Int("mlit.query.tile_y", y),
	)

	key := fmt.Sprintf("disaster:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.disaster.get(key); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XST001")))
		return cached, nil
	}
	if cached, ok := c.l2.disaster.get(ctx, key); ok {
		c.cache.disaster.set(key, cached)
		return cached, nil
	}
	telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XST001")))
	span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

	start := time.Now()
	var geoResp DisasterHistoryGeoJSON
	err := c.fetchTileGeoJSON(ctx, endpointDisasterHistory, z, x, y, &geoResp)
	latencySec := time.Since(start).Seconds()
	telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
		metric.WithAttributes(attribute.String("mlit.endpoint", "XST001")))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	result := make([]domain.DisasterHistoryItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		year := 0
		if len(f.Properties.DisasterDate) >= 4 {
			year, _ = strconv.Atoi(f.Properties.DisasterDate[:4])
		}
		result = append(result, domain.DisasterHistoryItem{
			Name: f.Properties.DisasterNameJa,
			Year: year,
		})
	}
	span.SetAttributes(attribute.Int("mlit.retry.count", 0))
	c.l2.disaster.set(ctx, key, result)
	c.cache.disaster.set(key, result)
	return result, nil
}

// FetchUrbanZoning はタイル座標で XKT001 を呼び出し都市計画区域/区域区分情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchUrbanZoning(ctx context.Context, z, x, y int) ([]domain.UrbanZoningItem, error) {
	key := fmt.Sprintf("urban_zoning:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.urbanZoning.get(key); ok {
		return cached, nil
	}
	if cached, ok := c.l2.urbanZoning.get(ctx, key); ok {
		c.cache.urbanZoning.set(key, cached)
		return cached, nil
	}
	var geoResp UrbanZoningGeoJSON
	if err := c.fetchTileGeoJSON(ctx, endpointUrbanZoning, z, x, y, &geoResp); err != nil {
		return nil, err
	}
	result := make([]domain.UrbanZoningItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.UrbanZoningItem{
			AreaClassificationJa: f.Properties.AreaClassificationJa,
			KubunID:              f.Properties.KubunID,
		})
	}
	c.l2.urbanZoning.set(ctx, key, result)
	c.cache.urbanZoning.set(key, result)
	return result, nil
}

// FetchLiquefaction はタイル座標で XKT025 を呼び出し液状化発生傾向情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchLiquefaction(ctx context.Context, z, x, y int) ([]domain.LiquefactionRiskItem, error) {
	key := fmt.Sprintf("liquefaction:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.liquefaction.get(key); ok {
		return cached, nil
	}
	if cached, ok := c.l2.liquefaction.get(ctx, key); ok {
		c.cache.liquefaction.set(key, cached)
		return cached, nil
	}
	var geoResp LiquefactionGeoJSON
	if err := c.fetchTileGeoJSON(ctx, endpointLiquefaction, z, x, y, &geoResp); err != nil {
		return nil, err
	}
	result := make([]domain.LiquefactionRiskItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.LiquefactionRiskItem{
			TendencyLevel: f.Properties.LiquefactionTendencyLevel,
			Note:          f.Properties.Note,
		})
	}
	c.l2.liquefaction.set(ctx, key, result)
	c.cache.liquefaction.set(key, result)
	return result, nil
}

// FetchFloodHazard はタイル座標で XKT026 を呼び出し洪水浸水想定区域情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchFloodHazard(ctx context.Context, z, x, y int) ([]domain.FloodHazardItem, error) {
	key := fmt.Sprintf("flood_hazard:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.floodHazard.get(key); ok {
		return cached, nil
	}
	if cached, ok := c.l2.floodHazard.get(ctx, key); ok {
		c.cache.floodHazard.set(key, cached)
		return cached, nil
	}
	var geoResp FloodHazardGeoJSON
	if err := c.fetchTileGeoJSON(ctx, endpointFloodHazard, z, x, y, &geoResp); err != nil {
		return nil, err
	}
	result := make([]domain.FloodHazardItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.FloodHazardItem{
			DepthRank: f.Properties.DepthRank,
			RiverName: f.Properties.RiverName,
		})
	}
	c.l2.floodHazard.set(ctx, key, result)
	c.cache.floodHazard.set(key, result)
	return result, nil
}

// FetchStormHazard はタイル座標で XKT027 を呼び出し高潮浸水想定区域情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchStormHazard(ctx context.Context, z, x, y int) ([]domain.StormHazardItem, error) {
	key := fmt.Sprintf("storm_hazard:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.stormHazard.get(key); ok {
		return cached, nil
	}
	if cached, ok := c.l2.stormHazard.get(ctx, key); ok {
		c.cache.stormHazard.set(key, cached)
		return cached, nil
	}
	var geoResp StormHazardGeoJSON
	if err := c.fetchTileGeoJSON(ctx, endpointStormHazard, z, x, y, &geoResp); err != nil {
		return nil, err
	}
	result := make([]domain.StormHazardItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.StormHazardItem{DepthJa: f.Properties.DepthJa})
	}
	c.l2.stormHazard.set(ctx, key, result)
	c.cache.stormHazard.set(key, result)
	return result, nil
}

// FetchTsunamiHazard はタイル座標で XKT028 を呼び出し津波浸水想定情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchTsunamiHazard(ctx context.Context, z, x, y int) ([]domain.TsunamiHazardItem, error) {
	key := fmt.Sprintf("tsunami_hazard:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.tsunamiHazard.get(key); ok {
		return cached, nil
	}
	if cached, ok := c.l2.tsunamiHazard.get(ctx, key); ok {
		c.cache.tsunamiHazard.set(key, cached)
		return cached, nil
	}
	var geoResp TsunamiHazardGeoJSON
	if err := c.fetchTileGeoJSON(ctx, endpointTsunamiHazard, z, x, y, &geoResp); err != nil {
		return nil, err
	}
	result := make([]domain.TsunamiHazardItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.TsunamiHazardItem{DepthJa: f.Properties.DepthJa})
	}
	c.l2.tsunamiHazard.set(ctx, key, result)
	c.cache.tsunamiHazard.set(key, result)
	return result, nil
}

// FetchLandslideHazard はタイル座標で XKT029 を呼び出し土砂災害警戒区域情報を取得する。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchLandslideHazard(ctx context.Context, z, x, y int) ([]domain.LandslideHazardItem, error) {
	key := fmt.Sprintf("landslide_hazard:%d:%d:%d", z, x, y)
	if cached, ok := c.cache.landslideHazard.get(key); ok {
		return cached, nil
	}
	if cached, ok := c.l2.landslideHazard.get(ctx, key); ok {
		c.cache.landslideHazard.set(key, cached)
		return cached, nil
	}
	var geoResp LandslideHazardGeoJSON
	if err := c.fetchTileGeoJSON(ctx, endpointLandslideHazard, z, x, y, &geoResp); err != nil {
		return nil, err
	}
	result := make([]domain.LandslideHazardItem, 0, len(geoResp.Features))
	for _, f := range geoResp.Features {
		result = append(result, domain.LandslideHazardItem{
			PhenomenonType: f.Properties.PhenomenonType,
			ZoneCode:       f.Properties.ZoneCode,
		})
	}
	c.l2.landslideHazard.set(ctx, key, result)
	c.cache.landslideHazard.set(key, result)
	return result, nil
}

// FetchRentStats は XIT001（priceClassification=03）から賃貸取引データを取得し、
// 月額賃料の中央値・平均値・件数を返す。area_sqm が 0 より大きい場合は
// 面積が area_sqm ± 50% の範囲のレコードのみを対象にフィルタリングする。
// キャッシュヒット時はAPIコールをスキップする（TTL: 24時間）。
func (c *Client) FetchRentStats(ctx context.Context, q LandPriceQuery, areaSqm float64) (domain.RentStatsResult, error) {
	ctx, span := otel.Tracer(mlitTracerName).Start(ctx, "mlit.FetchRentStats")
	defer span.End()

	span.SetAttributes(
		semconv.ServerAddress("www.reinfolib.mlit.go.jp"),
		semconv.ServerPort(443),
		semconv.URLScheme("https"),
		attribute.String("mlit.endpoint", "XIT001_rent"),
		attribute.String("mlit.query.area", q.Area),
		attribute.String("mlit.query.city", q.City),
	)

	cacheKeySuffix := fmt.Sprintf("rent:%s:%s:%d:%d:%d:%d:%.1f",
		q.Area, q.City, q.Year, q.Quarter, q.ToYear, q.ToQuarter, areaSqm)
	if cached, ok := c.cache.rentStats.get(cacheKeySuffix); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001_rent")))
		if len(cached) == 0 {
			return domain.RentStatsResult{}, nil
		}
		return cached[0], nil
	}
	if cached, ok := c.l2.rentStats.get(ctx, cacheKeySuffix); ok {
		span.SetAttributes(attribute.Bool("mlit.cache.hit", true))
		telemetry.MLITCacheHits.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001_rent")))
		c.cache.rentStats.set(cacheKeySuffix, cached)
		if len(cached) == 0 {
			return domain.RentStatsResult{}, nil
		}
		return cached[0], nil
	}
	telemetry.MLITCacheMisses.Add(ctx, 1, metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001_rent")))
	span.SetAttributes(attribute.Bool("mlit.cache.hit", false))

	if q.Area == "" {
		return domain.RentStatsResult{}, fmt.Errorf("area is required")
	}
	if q.Year == 0 || q.Quarter == 0 || q.ToYear == 0 || q.ToQuarter == 0 {
		return domain.RentStatsResult{}, fmt.Errorf("year, quarter, to_year, to_quarter are required")
	}

	params := url.Values{}
	params.Set("area", q.Area)
	params.Set("year", strconv.Itoa(q.Year))
	params.Set("quarter", strconv.Itoa(q.Quarter))
	params.Set("toYear", strconv.Itoa(q.ToYear))
	params.Set("toQuarter", strconv.Itoa(q.ToQuarter))
	params.Set("priceClassification", "03") // 賃貸
	if q.City != "" {
		params.Set("city", q.City)
	}
	apiURL := c.baseURL + endpointLandPrices + "?" + params.Encode()

	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			delay := retryBaseDelay * time.Duration(1<<uint(attempt-1))
			select {
			case <-ctx.Done():
				return domain.RentStatsResult{}, fmt.Errorf("context cancelled during retry: %w", ctx.Err())
			case <-time.After(delay):
			}
		}

		start := time.Now()
		result, err := c.doRentRequest(ctx, apiURL, areaSqm)
		latencySec := time.Since(start).Seconds()
		telemetry.MLITAPILatencyHistogram.Record(ctx, latencySec,
			metric.WithAttributes(attribute.String("mlit.endpoint", "XIT001_rent")))

		if err == nil {
			span.SetAttributes(attribute.Int("mlit.retry.count", attempt))
			if result.Count == 0 {
				c.l2.rentStats.set(ctx, cacheKeySuffix, []domain.RentStatsResult{})
				c.cache.rentStats.set(cacheKeySuffix, []domain.RentStatsResult{})
			} else {
				c.l2.rentStats.set(ctx, cacheKeySuffix, []domain.RentStatsResult{result})
				c.cache.rentStats.set(cacheKeySuffix, []domain.RentStatsResult{result})
			}
			return result, nil
		}
		lastErr = err
		if isClientError(err) {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return domain.RentStatsResult{}, err
		}
	}
	span.RecordError(lastErr)
	span.SetStatus(codes.Error, lastErr.Error())
	return domain.RentStatsResult{}, fmt.Errorf("rent stats API request failed after %d attempts: %w", maxRetries, lastErr)
}

// doRentRequest は賃貸取引データを取得してパースし、月額賃料統計を計算する。
func (c *Client) doRentRequest(ctx context.Context, apiURL string, areaSqm float64) (domain.RentStatsResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return domain.RentStatsResult{}, fmt.Errorf("request build error: %w", err)
	}
	if c.apiKey != "" {
		req.Header.Set("Ocp-Apim-Subscription-Key", c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return domain.RentStatsResult{}, fmt.Errorf("rent API request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return domain.RentStatsResult{}, &clientError{code: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		return domain.RentStatsResult{}, fmt.Errorf("rent API returned status %d", resp.StatusCode)
	}

	var apiResp APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return domain.RentStatsResult{}, fmt.Errorf("rent JSON decode error: %w", err)
	}
	if apiResp.Status != "OK" {
		return domain.RentStatsResult{}, fmt.Errorf("rent API status: %s", apiResp.Status)
	}

	return parseRentStats(apiResp.Data, areaSqm), nil
}

// parseRentStats は賃貸取引データから月額賃料の統計を算出する。
// areaSqm が 0 より大きい場合、面積が areaSqm の 50%〜150% の範囲のレコードのみ対象とする。
func parseRentStats(raw []Transaction, areaSqm float64) domain.RentStatsResult {
	var rents []float64
	for _, t := range raw {
		// 賃貸は TradePrice が月額賃料（円）
		price := parseFloat(t.TradePrice)
		if price <= 0 {
			continue
		}
		// 面積フィルタ（任意）
		if areaSqm > 0 {
			// Area フィールドは XIT001（賃貸）では専有面積（m²）を示す
			area := parseFloat(t.Area)
			if area <= 0 {
				continue
			}
			if area < areaSqm*0.5 || area > areaSqm*1.5 {
				continue
			}
		}
		rents = append(rents, price)
	}

	if len(rents) == 0 {
		return domain.RentStatsResult{}
	}

	sort.Float64s(rents)

	sum := 0.0
	for _, r := range rents {
		sum += r
	}
	avg := sum / float64(len(rents))

	n := len(rents)
	var median float64
	if n%2 == 0 {
		median = (rents[n/2-1] + rents[n/2]) / 2
	} else {
		median = rents[n/2]
	}

	return domain.RentStatsResult{
		Median:  median,
		Average: avg,
		Count:   n,
	}
}

// isLandType は取引種別が宅地(土地)かどうかを判定する
func isLandType(t string) bool {
	return strings.Contains(t, "宅地") && strings.Contains(t, "土地")
}

// parseFloat は国交省APIの文字列数値をfloat64にパースする
// カンマ区切りや全角文字に対応
func parseFloat(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "－" || s == "-" {
		return 0
	}
	// カンマ除去
	s = strings.ReplaceAll(s, ",", "")
	// 全角数字→半角 (簡易)
	s = strings.Map(func(r rune) rune {
		if r >= '０' && r <= '９' {
			return r - '０' + '0'
		}
		return r
	}, s)
	// 「以上」「未満」などの不要な文字を取り除く
	for _, suffix := range []string{"以上", "未満", "m²", "㎡", "坪", "円"} {
		s = strings.ReplaceAll(s, suffix, "")
	}
	s = strings.TrimSpace(s)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}
