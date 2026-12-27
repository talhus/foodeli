"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import Link from "next/link";
import { api, ApiError } from "@/lib/api";
import { Product, Store } from "@/types/api";
import { useCartStore } from "@/store/useCartStore";
import { useAuthStore } from "@/store/useAuthStore";
import { AuthModal } from "@/components/AuthModal";
import { ProductsGrid } from "@/components/home/ProductsGrid";
import { Button, buttonVariants } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import {
  ArrowLeft,
  MapPin,
  Store as StoreIcon,
  Loader2,
  AlertCircle,
  RefreshCw,
} from "lucide-react";
import { toast } from "sonner";

interface StoreDetailPageProps {
  storeId: string;
}

export function StoreDetailPage({ storeId }: StoreDetailPageProps) {
  const [store, setStore] = useState<Store | null>(null);
  const [products, setProducts] = useState<Product[]>([]);
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [isRetryable, setIsRetryable] = useState(true);
  const [authModalOpen, setAuthModalOpen] = useState(false);

  const requestIdRef = useRef(0);
  const { addItem, isLoading: isCartLoading } = useCartStore();
  const { user, isAuthenticated } = useAuthStore();
  const canAddToCart = !user || (user.role !== "merchant" && user.role !== "admin");

  const loadStoreData = useCallback(async () => {
    const requestId = ++requestIdRef.current;
    setIsLoading(true);
    setError(null);
    setIsRetryable(true);

    try {
      const [storeData, productsData] = await Promise.all([
        api.stores.getById(storeId),
        api.products.listByStore(storeId),
      ]);

      if (requestId !== requestIdRef.current) return;

      setStore(storeData);
      setProducts(Array.isArray(productsData) ? productsData : []);
    } catch (err: unknown) {
      if (requestId !== requestIdRef.current) return;

      console.error("Failed to load store details:", err);
      setStore(null);
      setProducts([]);

      if (err instanceof ApiError && err.status === 404) {
        setError("This restaurant could not be found.");
        setIsRetryable(false);
      } else if (err instanceof ApiError && err.status === 400) {
        setError("Invalid restaurant ID.");
        setIsRetryable(false);
      } else {
        const msg =
          err instanceof Error
            ? err.message
            : "Failed to load restaurant details. Please try again.";
        setError(msg);
        setIsRetryable(true);
      }
    } finally {
      if (requestId === requestIdRef.current) {
        setIsLoading(false);
      }
    }
  }, [storeId]);

  useEffect(() => {
    loadStoreData();
  }, [loadStoreData]);

  const handleAddToCart = async (product: Product) => {
    if (!canAddToCart) return;
    if (!isAuthenticated) {
      toast.info("Please sign in to add items to your cart");
      setAuthModalOpen(true);
      return;
    }
    if (!store) return;

    try {
      const added = await addItem(store.id, product.id, 1);
      if (added) {
        toast.success(`Added ${product.name} to cart`);
      }
    } catch (err: unknown) {
      const msg =
        err instanceof Error ? err.message : "Failed to add item to cart";
      toast.error(msg);
    }
  };

  return (
    <div className="space-y-6">
      <div className="space-y-2">
        <Link
          href="/"
          className="inline-flex items-center gap-1 text-sm font-medium text-muted-foreground hover:text-foreground transition-colors"
        >
          <ArrowLeft className="h-3.5 w-3.5" />
          <span>Back to Marketplace</span>
        </Link>

        {store && !isLoading && !error && (
          <div className="flex items-start gap-4 pt-1">
            <div className="flex h-12 w-12 shrink-0 items-center justify-center rounded-xl bg-primary/10 text-primary">
              <StoreIcon className="h-6 w-6" />
            </div>
            <div className="space-y-1">
              <h1 className="text-2xl sm:text-3xl font-bold tracking-tight">
                {store.name}
              </h1>
              <p className="flex items-center gap-1.5 text-sm text-muted-foreground">
                <MapPin className="h-4 w-4 shrink-0" />
                <span>{store.address}</span>
              </p>
            </div>
          </div>
        )}
      </div>

      {isLoading ? (
        <div className="flex items-center justify-center p-16">
          <Loader2 className="h-8 w-8 animate-spin text-primary" />
        </div>
      ) : error || !store ? (
        <Card className="p-8 text-center space-y-4 border-destructive/20 bg-destructive/5">
          <AlertCircle className="h-10 w-10 text-destructive mx-auto" />
          <div className="space-y-1">
            <h2 className="font-semibold text-foreground">
              Could not load restaurant
            </h2>
            <p className="text-sm text-muted-foreground">
              {error || "This restaurant could not be found."}
            </p>
          </div>
          <div className="flex items-center justify-center gap-2">
            {isRetryable && (
              <Button
                onClick={() => loadStoreData()}
                variant="outline"
                size="sm"
                className="gap-2"
              >
                <RefreshCw className="h-4 w-4" />
                <span>Try Again</span>
              </Button>
            )}
            <Link
              href="/"
              className={buttonVariants({ variant: "default", size: "sm" })}
            >
              Back to Marketplace
            </Link>
          </div>
        </Card>
      ) : (
        <ProductsGrid
          store={store}
          products={products}
          isLoading={false}
          isCartLoading={isCartLoading}
          canAddToCart={canAddToCart}
          onAddToCart={handleAddToCart}
        />
      )}

      <AuthModal open={authModalOpen} onOpenChange={setAuthModalOpen} />
    </div>
  );
}
