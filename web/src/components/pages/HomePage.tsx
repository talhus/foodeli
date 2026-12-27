"use client";

import { useEffect, useState } from "react";
import { api } from "@/lib/api";
import { Store } from "@/types/api";
import { StoresGrid } from "@/components/home/StoresGrid";

export function HomePage() {
  const [stores, setStores] = useState<Store[]>([]);
  const [isLoadingStores, setIsLoadingStores] = useState(true);

  useEffect(() => {
    async function loadStores() {
      try {
        const data = await api.stores.list();
        setStores(data || []);
      } catch (err) {
        console.error("Failed to load stores:", err);
      } finally {
        setIsLoadingStores(false);
      }
    }
    loadStores();
  }, []);

  return (
    <div className="space-y-8">
      <StoresGrid stores={stores} isLoading={isLoadingStores} />
    </div>
  );
}
