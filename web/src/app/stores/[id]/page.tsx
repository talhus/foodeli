import { StoreDetailPage } from "@/components/pages/StoreDetailPage";

interface StorePageProps {
  params: {
    id: string;
  };
}

export default function Page({ params }: StorePageProps) {
  return <StoreDetailPage storeId={params.id} />;
}
