import os 
import cv2
import torch
import random
import numpy as np
from torch.utils.data import Dataset, DataLoader
from torchvision import transforms
from torchvision.utils import save_image

def overhead_lightning(img: np.ndarray, gamma: float):
     h, w = img.shape[:2]
     inv_gamma = 1.0 / gamma
     table = np.array([((i / 255.0) ** inv_gamma) * 255 for i in np.arange(0, 256)]).astype("uint8")
     darkened_img = cv2.LUT(img, table)

     darkened_image = cv2.LUT(img, table)
     mask = np.zeros((h, w, 1), dtype=np.float32)
    
     shadow_start = int(h * 0.15) # Mulai dari bawah dahi
     shadow_end = int(h * 0.55)   # Berakhir di bawah mata / atas hidung
    
    # Buat gradien vertikal agar transisi bayangannya natural (tidak kaku seperti garis)
     for y in range(shadow_start, shadow_end):
        # Intensitas bayangan paling gelap di tengah area mata, memudar ke bawah
        intensity = np.sin(((y - shadow_start) / (shadow_end - shadow_start)) * np.pi)
        mask[y, :, 0] = intensity * 0.8  # Max opacity bayangan 80%
        
    # 3. Blend gambar asli dengan gambar gelap berdasarkan mask
     result_img = (img * (1.0 - mask) + darkened_img * mask).astype("uint8")
    
     return result_img
def heavy_jpg(img:np.ndarray, dimensions: tuple, quality:int): 
    # dimensions = (40, 40)
    original_h, original_w = img.shape[:2]
    # upscaled_dimensions = (250, 250)

    img_small = cv2.resize(img, dimensions, interpolation=cv2.INTER_LINEAR)
    img_big = cv2.resize(img_small, (original_w, original_h), interpolation=cv2.INTER_LINEAR)

    encode_param = [int(cv2.IMWRITE_JPEG_QUALITY),  quality]
    success, encimg = cv2.imencode('.jpg', img_big, encode_param)
    if success:
        final_img = cv2.imdecode(encimg, 1)
        return final_img
    else:
        return img_big
    
class LFWDataset(Dataset): 
    def __init__(self, root_dir, pairs_path, transform=None, use_degradation=False):
        self.root_dir = root_dir
        self.pairs_path = pairs_path
        self.transform = transform
        self.use_degradation = use_degradation
        self.pairs = self._read_pairs()
    
    def _read_pairs(self):
        pairs = []
        missing_count = 0
        with open(self.pairs_path, 'r') as f:
            # Baris pertama pairs.txt biasanya berisi jumlah set (contoh: "10 300"), kita lewati saja
            lines = f.readlines()[1:] 
            
            for line in lines:
                parts = [p.strip() for p in line.strip().split(',') if p.strip()]
                
                # Format pasangan Match (Positif): Nama, ID_Foto_1, ID_Foto_2
                if len(parts) == 3:
                    name = parts[0]
                    # Merakit nama file sesuai format baku LFW (contoh: Abel_Pacheco_0001.jpg)
                    img1 = f"{name}_{parts[1].zfill(4)}.jpg"
                    img2 = f"{name}_{parts[2].zfill(4)}.jpg"
                    
                    path1 = os.path.join(self.root_dir, name, img1)
                    path2 = os.path.join(self.root_dir, name, img2)
                    if os.path.exists(path1) and os.path.exists(path2):
                         pairs.append((path1, path2, 1))
                    else:
                         missing_count += 1
                         # 1 berarti orang yang sama
                
                # Format pasangan Mismatch (Negatif): Nama_1, ID_Foto_1, Nama_2, ID_Foto_2
                elif len(parts) == 4:
                    name1 = parts[0]
                    name2 = parts[2]
                    
                    img1 = f"{name1}_{parts[1].zfill(4)}.jpg"
                    img2 = f"{name2}_{parts[3].zfill(4)}.jpg"
                    
                    path1 = os.path.join(self.root_dir, name1, img1)
                    path2 = os.path.join(self.root_dir, name2, img2)
                    if os.path.exists(path1) and os.path.exists(path2):
                         pairs.append((path1, path2, 0))
                    else:
                         missing_count += 1

                     # 0 berarti orang berbeda
            

            print(f"-> Memuat {len(pairs)} pasangan LFW yang valid. (Melewati {missing_count} pasangan karena file tidak ditemukan hasil alignment).")
            return pairs
    
    def __len__(self): 
        return len(self.pairs)
    
    def apply_deterministic_degradation(self, image: np.ndarray) -> np.ndarray: 

        # degraded_img = image.copy()
        fixed_quality = 32           # Antara 20-45
        fixed_size = (45, 45)        # Antara 30-60
        fixed_gamma = 2.5            # Antara 1.8-3.2

        degraded_img = heavy_jpg(image, dimensions=fixed_size, quality=fixed_quality)
        degraded_img = overhead_lightning(degraded_img, gamma=fixed_gamma)

        return degraded_img
    def __getitem__(self, idx):
        path1, path2, is_same = self.pairs[idx]

        img1 = cv2.imread(path1)
        img2 = cv2.imread(path2)

        if img1 is None or img2 is None: 
            raise ValueError(f"Gagal memuat gambar pada pasangan: {path1} atau {path2}")
        
        if self.use_degradation: 
            img1 = self.apply_deterministic_degradation(img1)
            img2 = self.apply_deterministic_degradation(img2)

        img1 = cv2.cvtColor(img1, cv2.COLOR_BGR2RGB)
        img2 = cv2.cvtColor(img2, cv2.COLOR_BGR2RGB)

        if self.transform is not None: 
            img1 = self.transform(img1)
            img2 = self.transform(img2)

        return img1, img2, torch.tensor(is_same, dtype=torch.float32)
    





        # super().__init__()

class VisaBorderDataset(Dataset): 
    def __init__(self, image_paths, labels, transform=None):
        self.image_paths = image_paths
        self.labels = labels
        self.transform = transform

    def __len__(self):
        return len(self.image_paths)
    

    
    def apply_stochastic_degradation(self, image: np.ndarray) -> np.ndarray:
        degraded_img = image.copy()
        
        # GERBANG UTAMA: 30% gambar lolos bersih
        if random.random() < 0.30:
            return degraded_img 
            
        # SISA 70%: Masuk ke zona degradasi (independent)
        if random.random() < 0.60:
            rand_quality = random.randint(20, 45) 
            rand_size = random.randint(30, 60)
            # Pastikan fungsi heavy_jpg dan overhead_lightning sudah terdefinisi di script Anda
            degraded_img = heavy_jpg(degraded_img, dimensions=(rand_size, rand_size), quality=rand_quality)
            
        if random.random() < 0.40:
            rand_gamma = random.uniform(1.8, 3.2)
            degraded_img = overhead_lightning(degraded_img, gamma=rand_gamma)
            
        return degraded_img
    
    def __getitem__(self, index):

        img_path = self.image_paths[index]
        label = self.labels[index]

        img = cv2.imread(img_path)
        if img is None: 
            raise ValueError(f"Gagal memuat gambar: {img_path}")
        img = self.apply_stochastic_degradation(img)
        img = cv2.cvtColor(img, cv2.COLOR_BGR2RGB)

        if self.transform is not None: 
            img = self.transform(img)

        return img, label
    

# def test_dataset(): 
#     img_name = " Aliando_Syarief_001.jpg"
    
#     if not os.path.exists(img_name): 
#         print(f"Error: File '{img_name}' tidak ditemukan. Siapkan 1 gambar wajah dulu.")
#         return
    
#     image_paths = [img_name] * 10
#     labels = [1] * 10

#     train_transform = transforms.Compose([
#         transforms.ToPILImage(),
#         transforms.Resize((112, 112)),
#         transforms.RandomHorizontalFlip(p=0.5),
#         transforms.ToTensor(),
#         transforms.Normalize(mean=[0.5, 0.5, 0.5], std=[0.5, 0.5, 0.5])
#     ])

#     dataset = VisaBorderDataset(image_paths=image_paths, labels=labels, transform=train_transform)
#     augmented_tensors = []

#     print("Memproses augementasi")

#     for i in range(len(dataset)): 
#         img_tensor, label = dataset[i]
#         augmented_tensors.append(img_tensor)

#     batch_tensor = torch.stack(augmented_tensors)
#     output_dir = "test_output"
#     os.makedirs(output_dir, exist_ok=True)

#     output_filename = os.path.join(output_dir, "hasil_test_data_loader.jpg")
#     save_image(batch_tensor, output_filename, nrow=5)
#     print(f"Selesai! Silakan cek file di: {output_filename}")

# if __name__ == "__main__":
#     test_dataset()
    


