variable "TAG" {
  default = "latest"
}

group "default" {
  targets = [
    "frontend",
    "cartservice",
    "productcatalogservice",
    "currencyservice",
    "paymentservice",
    "shippingservice",
    "emailservice",
    "checkoutservice",
    "recommendationservice",
    "adservice",
    "shoppingassistantservice",
    "loadgenerator"
  ]
}

# ----------------------
# Frontend
# ----------------------
# キャッシュの保存に失敗しても、イメージには影響しないため、ビルドは続ける (ignore-error)
target "frontend" {
  context = "./src/frontend"
  dockerfile = "Dockerfile"
  tags = ["ghcr.io/ryuichimatsuyama/frontend:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/frontend:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/frontend:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Cart
# ----------------------
target "cartservice" {
  context = "./src/cartservice/src"
  dockerfile = "Dockerfile"
  tags = ["ghcr.io/ryuichimatsuyama/cartservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/cartservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/cartservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Product Catalog
# ----------------------
target "productcatalogservice" {
  context = "./src/productcatalogservice"
  dockerfile = "Dockerfile"
  tags = ["ghcr.io/ryuichimatsuyama/productcatalogservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/productcatalogservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/productcatalogservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Currency
# ----------------------
target "currencyservice" {
  context = "./src/currencyservice"
  dockerfile = "Dockerfile"
  # キャッシュが残るとapk upgradeが実行されず、OSの脆弱性の修正が入らない
  no-cache-filter = ["final"]
  tags = ["ghcr.io/ryuichimatsuyama/currencyservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/currencyservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/currencyservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Payment
# ----------------------
target "paymentservice" {
  context = "./src/paymentservice"
  dockerfile = "Dockerfile"
  tags = ["ghcr.io/ryuichimatsuyama/paymentservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/paymentservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/paymentservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Shipping
# ----------------------
target "shippingservice" {
  context = "./src/shippingservice"
  dockerfile = "Dockerfile"
  tags = ["ghcr.io/ryuichimatsuyama/shippingservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/shippingservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/shippingservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Email
# ----------------------
target "emailservice" {
  context = "./src/emailservice"
  dockerfile = "Dockerfile"
  # キャッシュが残るとapk upgradeが実行されず、OSの脆弱性の修正が入らない
  no-cache-filter = ["final"]
  tags = ["ghcr.io/ryuichimatsuyama/emailservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/emailservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/emailservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Checkout
# ----------------------
target "checkoutservice" {
  context = "./src/checkoutservice"
  dockerfile = "Dockerfile"
  tags = ["ghcr.io/ryuichimatsuyama/checkoutservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/checkoutservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/checkoutservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Recommendation
# ----------------------
target "recommendationservice" {
  context = "./src/recommendationservice"
  dockerfile = "Dockerfile"
  # キャッシュが残るとapk upgradeが実行されず、OSの脆弱性の修正が入らない
  no-cache-filter = ["final"]
  tags = ["ghcr.io/ryuichimatsuyama/recommendationservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/recommendationservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/recommendationservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# Ad Service
# ----------------------
target "adservice" {
  context = "./src/adservice"
  dockerfile = "Dockerfile"
  # キャッシュが残るとOSの更新が実行されず、脆弱性の修正が入らない
  no-cache-filter = ["final"]
  tags = ["ghcr.io/ryuichimatsuyama/adservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/adservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/adservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# shoppingassistantservice
# ----------------------
target "shoppingassistantservice" {
  context = "./src/shoppingassistantservice"
  dockerfile = "Dockerfile"
  # キャッシュが残るとOSの更新が実行されず、脆弱性の修正が入らない
  no-cache-filter = ["final"]
  tags = ["ghcr.io/ryuichimatsuyama/shoppingassistantservice:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/shoppingassistantservice:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/shoppingassistantservice:cache,mode=max,ignore-error=true"
  ]
}

# ----------------------
# loadgenerator
# ----------------------
target "loadgenerator" {
  context = "./src/loadgenerator"
  dockerfile = "Dockerfile"
  # キャッシュが残るとOSの更新が実行されず、脆弱性の修正が入らない
  no-cache-filter = ["final"]
  tags = ["ghcr.io/ryuichimatsuyama/loadgenerator:${TAG}"]

  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/loadgenerator:cache"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/loadgenerator:cache,mode=max,ignore-error=true"
  ]
}

target "_common" {
  cache-from = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/cache:latest"
  ]

  cache-to = [
    "type=registry,ref=ghcr.io/ryuichimatsuyama/cache:latest,mode=max"
  ]
}

